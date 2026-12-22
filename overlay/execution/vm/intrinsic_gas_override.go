// Copyright 2024 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

//go:build embedded

package vm

import (
	"github.com/erigontech/erigon/common/math"
	"github.com/erigontech/erigon/execution/protocol/params"
)

// Intrinsic gas override keys.
const (
	GasKeyTxBase           = "TX_BASE"
	GasKeyTxCreateBase     = "TX_CREATE_BASE"
	GasKeyTxCall           = "TX_CALL"
	GasKeyTxValue          = "TX_VALUE"
	GasKeyTxDataZero       = "TX_DATA_ZERO"
	GasKeyTxDataNonZero    = "TX_DATA_NONZERO"
	GasKeyTxAccessListAddr = "TX_ACCESS_LIST_ADDR"
	GasKeyTxAccessListKey  = "TX_ACCESS_LIST_KEY"
	GasKeyTxInitCodeWord   = "TX_INIT_CODE_WORD"
	GasKeyTxFloorPerToken  = "TX_FLOOR_PER_TOKEN"
	GasKeyTxAuthCost       = "TX_AUTH_COST"
)

// HasIntrinsicOverrides returns true if any intrinsic gas keys are overridden.
func (g *GasSchedule) HasIntrinsicOverrides() bool {
	if g == nil || g.Overrides == nil {
		return false
	}

	for _, key := range []string{
		GasKeyTxBase, GasKeyTxCreateBase, GasKeyTxCall, GasKeyTxValue, GasKeyTxDataZero, GasKeyTxDataNonZero,
		GasKeyTxAccessListAddr, GasKeyTxAccessListKey, GasKeyTxInitCodeWord,
		GasKeyTxFloorPerToken, GasKeyTxAuthCost,
	} {
		if _, ok := g.Overrides[key]; ok {
			return true
		}
	}

	return false
}

// intrinsicToWordSize returns the ceiled word size required for init code.
// Copied from fixedgas.toWordSize to match upstream overflow guard.
func intrinsicToWordSize(size uint64) uint64 {
	if size > math.MaxUint64-31 {
		return math.MaxUint64/32 + 1
	}

	return (size + 31) / 32
}

// intrinsicDefaults is what a fork charges for the parts of intrinsic gas that Amsterdam repriced.
type intrinsicDefaults struct {
	base, createBase, call, value       uint64
	accessListAddr, accessListKey, auth uint64
	floorPerToken                       uint64
}

var (
	pragueIntrinsic = intrinsicDefaults{
		base:           params.TxGas,
		createBase:     params.TxGasContractCreation,
		accessListAddr: params.TxAccessListAddressGas,
		accessListKey:  params.TxAccessListStorageKeyGas,
		auth:           params.PerEmptyAccountCost,
		floorPerToken:  params.TxTotalCostFloorPerToken,
	}

	// EIP-2780, EIP-7976, EIP-8037 and EIP-8038. The v3.3.10 params do not have these.
	amsterdamIntrinsic = intrinsicDefaults{
		base:           12_000,
		createBase:     24_000,
		call:           3_000,
		value:          6_000,
		accessListAddr: 2_900,
		accessListKey:  2_000,
		auth:           7_816,
		floorPerToken:  16,
	}
)

// CalcCustomIntrinsicGas recalculates intrinsic gas using GasSchedule overrides.
//
// Mirrors erigon's intrinsic gas calculation (mdgas.CalcIntrinsicGas). We duplicate rather
// than patch the original because patching would require changing the function
// signature and updating all callers (5+ files) on every rebase. If upstream adds new
// intrinsic gas components, update this function to match.
//
// GasKeyTxCall and GasKeyTxValue are what a transaction pays for calling an account other than
// its sender, and for sending it value. They are 0 before Amsterdam.
//
// Only called when HasIntrinsicOverrides() is true.
func CalcCustomIntrinsicGas(
	schedule *GasSchedule,
	data []byte,
	accessListLen, storageKeysLen uint64,
	isContractCreation bool,
	isEIP2, isEIP2028, isEIP3860, isEIP7623 bool,
	authorizationsLen uint64,
	isSelfTransfer, hasValue, isAmsterdam bool,
) (gas uint64, floorGas uint64) {
	defaults := pragueIntrinsic
	if isAmsterdam {
		defaults = amsterdamIntrinsic
	}

	overflowed := false
	mul := func(x, y uint64) uint64 {
		product, overflow := math.SafeMul(x, y)
		overflowed = overflowed || overflow

		return product
	}
	add := func(x, y uint64) uint64 {
		sum, overflow := math.SafeAdd(x, y)
		overflowed = overflowed || overflow

		return sum
	}

	gas = schedule.GetOr(GasKeyTxBase, defaults.base)
	floorGas = gas

	switch {
	case isContractCreation && isEIP2:
		gas = schedule.GetOr(GasKeyTxCreateBase, defaults.createBase)
		if isAmsterdam {
			floorGas = gas
		}
	case !isContractCreation && !isSelfTransfer:
		gas = add(gas, schedule.GetOr(GasKeyTxCall, defaults.call))
		if hasValue {
			gas = add(gas, schedule.GetOr(GasKeyTxValue, defaults.value))
		}

		floorGas = gas
	}

	dataLen := uint64(len(data))

	var nz uint64
	for _, b := range data {
		if b != 0 {
			nz++
		}
	}

	nonZeroGas := params.TxDataNonZeroGasFrontier
	if isEIP2028 {
		nonZeroGas = params.TxDataNonZeroGasEIP2028
	}

	gas = add(gas, mul(nz, schedule.GetOr(GasKeyTxDataNonZero, nonZeroGas)))
	gas = add(gas, mul(dataLen-nz, schedule.GetOr(GasKeyTxDataZero, params.TxDataZeroGas)))

	if isContractCreation && isEIP3860 {
		gas = add(gas, mul(intrinsicToWordSize(dataLen), schedule.GetOr(GasKeyTxInitCodeWord, params.InitCodeWordGas)))
	}

	gas = add(gas, mul(accessListLen, schedule.GetOr(GasKeyTxAccessListAddr, defaults.accessListAddr)))
	gas = add(gas, mul(storageKeysLen, schedule.GetOr(GasKeyTxAccessListKey, defaults.accessListKey)))
	gas = add(gas, mul(authorizationsLen, schedule.GetOr(GasKeyTxAuthCost, defaults.auth)))

	floorPerToken := schedule.GetOr(GasKeyTxFloorPerToken, defaults.floorPerToken)

	switch {
	case isAmsterdam:
		// Every byte is 4 tokens (EIP-7976), and an access list pays for its bytes whether or not the
		// floor applies (EIP-7981).
		accessListGas := mul(4*floorPerToken, add(mul(accessListLen, 20), mul(storageKeysLen, 32)))
		gas = add(gas, accessListGas)
		floorGas = add(add(floorGas, accessListGas), mul(4*dataLen, floorPerToken))
	case isEIP7623:
		floorGas = add(floorGas, mul(dataLen+3*nz, floorPerToken))
	}

	if overflowed {
		return 0, 0
	}

	return gas, floorGas
}
