//go:build embedded && erigon_main

package xatu

import (
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/vm"
)

// apply-erigone-patch.sh leaves this file and its test out for erigon releases without the V2 hooks (v3.7). They
// schedule Amsterdam on no network, so there is no state gas for the legacy hooks to miss.
func init() {
	addStateGasHooks = func(t *StructLogTracer, hooks *tracing.Hooks) {
		hooks.OnOpcodeV2 = func(pc uint64, opcode byte, gas mdgas.MdGas, cost mdgas.MdGasCost, scope tracing.OpContext, rData []byte, depth int, err error) {
			t.captureOpcode(pc, opcode, gas, cost.Execution, cost.State, scope, rData, depth, err)
		}
		hooks.OnExitV2 = t.captureExit
		hooks.OnGasChangeV2 = t.topLevel.change
	}

	addSimulationStateGasHooks = func(t *SimulationTracer, hooks *tracing.Hooks) {
		hooks.OnOpcodeV2 = func(pc uint64, opcode byte, gas mdgas.MdGas, cost mdgas.MdGasCost, scope tracing.OpContext, rData []byte, depth int, err error) {
			t.OnOpcode(pc, opcode, gas.Execution, cost.Execution, scope, rData, depth, err)

			if cost.State != 0 && err == nil {
				t.stateGas.charge(vm.OpCode(opcode), t.opcodeIndex(), cost.State, scope)
			}
		}
		hooks.OnExitV2 = func(depth int, output []byte, gasUsed mdgas.MdGasUsage, err error, reverted bool) {
			deposit := t.stateGas.exit(gasUsed.State, reverted)
			if depth == 0 {
				t.topLevel.exit(output, gasUsed.Execution, deposit, t.schedule.ToVMGasSchedule().GetOr(vm.GasKeyKeccak256Word, params.Keccak256WordGas), err)
			}

			t.OnExit(depth, output, gasUsed.Execution, err, reverted)
		}
		hooks.OnGasChangeV2 = t.topLevel.change
	}
}

// change records a gas change that belongs to the transaction and not to one of its frames.
func (g *topLevelGas) change(before, after mdgas.MdGas, reason tracing.GasChangeReason) {
	switch reason {
	case tracing.GasChangeTxAuthorization:
		charged := before.Total() - after.Total()
		g.total += charged

		// An authorization pays ACCOUNT_WRITE in execution gas, and a new account and its delegation in state gas.
		if charged != params.AccountWriteCostEIP8038 {
			g.state += charged
		}
	case tracing.GasChangeRuntimeNewAccount:
		g.total += before.Total() - after.Total()
		g.state += before.Total() - after.Total()
	case tracing.GasChangeDelegatedDesignation:
		g.total += before.Total() - after.Total()
	case tracing.GasChangeRefundAccountCreation:
		// CALL and CREATE opcodes that fail get theirs back while the root frame still runs.
		if g.exited {
			g.total -= after.Total() - before.Total()
			g.state -= after.Total() - before.Total()
		}
	case tracing.GasChangeCallFailedExecution:
		// A creation that ran out of gas also loses what it got back for its account.
		if g.exited {
			g.total += before.Total() - after.Total()
		}
	}
}
