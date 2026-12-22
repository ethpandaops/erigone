//go:build embedded && erigon_main

package xatu

import (
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/vm"
)

// calcIntrinsicGas calculates a transaction's intrinsic gas the way erigon's TxnExecutor does, applying
// custom gas schedule overrides if there are any.
func calcIntrinsicGas(msg protocol.Message, chainRules *chain.Rules, gasSchedule *CustomGasSchedule) uint64 {
	args := mdgas.IntrinsicGasCalcArgs{
		Data:               msg.Data(),
		AuthorizationsLen:  uint64(len(msg.Authorizations())),
		AccessListLen:      uint64(len(msg.AccessList())),
		StorageKeysLen:     uint64(msg.AccessList().StorageKeys()),
		IsContractCreation: msg.To().IsNil(),
		IsSelfTransfer:     !msg.To().IsNil() && msg.To() == msg.From(),
		HasValue:           !msg.Value().IsZero(),
		IsEIP2:             chainRules.IsHomestead,
		IsEIP2028:          chainRules.IsIstanbul,
		IsEIP3860:          chainRules.IsShanghai,
		IsEIP7623:          chainRules.IsPrague,
		IsEIP7976:          chainRules.IsAmsterdam,
		IsEIP7981:          chainRules.IsAmsterdam,
		IsEIP2780:          chainRules.IsAmsterdam,
	}

	if schedule := gasSchedule.ToVMGasSchedule(); schedule.HasIntrinsicOverrides() {
		gas, _ := vm.CalcCustomIntrinsicGas(
			schedule, args.Data, args.AccessListLen, args.StorageKeysLen, args.IsContractCreation,
			args.IsEIP2, args.IsEIP2028, args.IsEIP3860, args.IsEIP7623, args.AuthorizationsLen,
			args.IsSelfTransfer, args.HasValue, args.IsEIP2780,
		)

		return gas
	}

	result, _ := mdgas.IntrinsicGas(args)

	return result.ExecutionGas
}
