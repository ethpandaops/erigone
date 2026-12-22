//go:build embedded && erigon_main

package xatu

import (
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/tracing"
)

// apply-erigone-patch.sh leaves this file and its test out for erigon releases without the V2 hooks (v3.7). They
// schedule Amsterdam on no network, so there is no state gas for the legacy hooks to miss.
func init() {
	addStateGasHooks = func(t *StructLogTracer, hooks *tracing.Hooks) {
		hooks.OnOpcodeV2 = func(pc uint64, opcode byte, gas mdgas.MdGas, cost mdgas.MdGasCost, scope tracing.OpContext, rData []byte, depth int, err error) {
			t.captureOpcode(pc, opcode, gas, cost.Execution, cost.State, scope, rData, depth, err)
		}
		hooks.OnExitV2 = t.captureExit
	}
}
