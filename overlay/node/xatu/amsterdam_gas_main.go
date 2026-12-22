//go:build embedded && erigon_main

package xatu

import (
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/vm"
)

func isAmsterdam(rules *chain.Rules) bool { return rules.IsAmsterdam }

// setAmsterdamGas replaces the dynamic and intrinsic gas defaults that Amsterdam changed. State creation
// moved to state gas, so the parameters that priced it before are gone.
func setAmsterdamGas(schedule map[string]uint64) {
	for _, key := range []string{vm.GasKeySstoreSet, vm.GasKeySstoreReset, vm.GasKeyCallNewAccount, vm.GasKeyCreateData} {
		delete(schedule, key)
	}

	schedule[vm.GasKeyStateByte] = params.CostPerStateByte
	schedule[vm.GasKeySloadCold] = params.ColdStorageAccessCostEIP8038
	schedule[vm.GasKeySstoreWrite] = params.StorageWriteCostEIP8038
	schedule[vm.GasKeyCallCold] = params.ColdAccountAccessCostEIP8038
	schedule[vm.GasKeyCallValueXfer] = params.CallValueTransferGasEIP8038
	schedule[vm.GasKeyCreateBySelfDestruct] = params.AccountWriteCostEIP8038

	schedule[vm.GasKeyTxBase] = params.TxBaseEIP2780
	schedule[vm.GasKeyTxCreateBase] = params.TxBaseEIP2780 + params.CreateAccessEIP2780
	schedule[vm.GasKeyTxCall] = params.ColdAccountAccessEIP2780
	schedule[vm.GasKeyTxValue] = params.TxValueCostEIP2780
	schedule[vm.GasKeyTxAccessListAddr] = params.TxAccessListAddressGasEIP8038
	schedule[vm.GasKeyTxAccessListKey] = params.TxAccessListStorageKeyGasEIP8038
	schedule[vm.GasKeyTxAuthCost] = params.ExecutionPerAuthBaseCostEIP8038
	schedule[vm.GasKeyTxFloorPerToken] = params.TxTotalCostFloorPerTokenEIP7976
}
