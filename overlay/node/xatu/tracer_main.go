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

//go:build embedded && erigon_main

package xatu

import (
	"encoding/hex"
	"errors"

	"github.com/holiman/uint256"

	"github.com/ethpandaops/execution-processor/pkg/ethereum/execution"

	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/protocol/params"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
)

// opcodeStrings is a pre-computed lookup table for opcode string representations.
// This eliminates the map lookup overhead in vm.OpCode.String() for every opcode.
//
// OPTIMIZATION: Array lookup is ~20x faster than map lookup.
// Before: op.String() does map lookup per opcode
// After: opcodeStrings[opcode] is direct array index
var opcodeStrings [256]string

func init() {
	for i := 0; i < 256; i++ {
		opcodeStrings[i] = vm.OpCode(i).String()
	}
}

// StructLogConfig configures the structlog tracer.
type StructLogConfig struct {
	DisableMemory    bool
	DisableStack     bool
	DisableStorage   bool
	EnableReturnData bool
}

// pendingCreate tracks a CREATE/CREATE2 opcode waiting for its result address.
type pendingCreate struct {
	logIndex int // Index into logs slice
	depth    int // Depth at which CREATE was executed
}

// StructLogTracer captures structlog traces for execution-processor.
//
// OPTIMIZATION NOTES:
// This tracer is optimized for embedded mode where execution-processor runs
// in-process with erigon. Key optimizations:
//
//  1. Conditional stack capture: Full stack is NOT captured. Instead, only
//     CallToAddress is extracted for CALL-family opcodes (CALL, STATICCALL,
//     DELEGATECALL, CALLCODE). This eliminates ~99% of stack-related allocations.
//
//  2. Pre-computed opcode strings: opcodeStrings[256] array provides O(1) lookup
//     instead of map-based vm.OpCode.String().
//
//  3. Efficient address extraction: Uses uint256.Bytes20() which returns a fixed
//     [20]byte array, avoiding big.Int conversion entirely.
//
//  4. Inline GasUsed computation: GasUsed is computed during tracing by tracking
//     gas differences between consecutive opcodes at the same depth. This eliminates
//     the post-processing pass in execution-processor.
//
//  5. Inline CREATE address resolution: CREATE/CREATE2 addresses are resolved when
//     the constructor returns, extracting the result from the stack. This eliminates
//     the multi-pass ComputeCreateAddresses() scan in execution-processor.
type StructLogTracer struct {
	cfg        StructLogConfig
	logs       []execution.StructLog
	output     []byte
	err        error
	env        *tracing.VMContext
	gasUsed    uint64
	returnData []byte

	// lastReturnData and lastReturnDataHex hold the most recent return-data buffer and its encoding.
	lastReturnData    []byte
	lastReturnDataHex *string

	// pendingIdx tracks the index of the pending (last seen) log at each call depth.
	// Used to compute GasUsed inline, from the pendingGas the log started with.
	// Index -1 means no pending log at that depth.
	pendingIdx []int

	// pendingGas is, for the pending log at each call depth, the gas its frame would have left
	// without the state gas (EIP-8037) it used. Only execution gas lowers it.
	pendingGas []uint64

	// stateGas holds the transaction's state gas until GetTraceTransaction settles it onto the logs.
	stateGas stateGas

	// pendingCreates tracks CREATE/CREATE2 opcodes waiting for their result address.
	// When execution returns to the CREATE's depth, the created address is on the stack.
	pendingCreates []pendingCreate

	// lastCallIdx is the index of the last log when it is a CALL-family opcode, or -1:
	// the call a precompile entry belongs to. A frame transaction (EIP-8141) can enter a
	// precompile with no CALL opcode behind it.
	lastCallIdx int

	// pendingPrecompile is the index of the CALL-family log whose precompile call has
	// entered and not yet exited, or -1. Precompiles run no opcodes and call nothing, so
	// the next exit is theirs.
	pendingPrecompile int

	// rootPrecompile is the transaction's own call when it is sent straight to a precompile.
	rootPrecompile *execution.PrecompileCall

	// amsterdam is set when the EVM runs Amsterdam rules.
	amsterdam bool

	// frameTransaction is set for an EIP-8141 transaction, whose frames all end at depth 0.
	frameTransaction bool

	topLevel topLevelGas
}

// NewStructLogTracer creates a new structlog tracer.
func NewStructLogTracer(cfg StructLogConfig) *StructLogTracer {
	return &StructLogTracer{
		cfg:               cfg,
		logs:              make([]execution.StructLog, 0, 256),
		pendingIdx:        make([]int, 0, 16), // EVM max depth is 1024, but 16 is typical
		pendingCreates:    nil,
		lastCallIdx:       -1,
		pendingPrecompile: -1,
	}
}

// addStateGasHooks adds the hooks that report state gas, when erigon has them. They take precedence
// over OnOpcode and OnExit.
var addStateGasHooks = func(*StructLogTracer, *tracing.Hooks) {}

// Hooks returns the tracing hooks for the EVM.
func (t *StructLogTracer) Hooks() *tracing.Hooks {
	hooks := &tracing.Hooks{
		OnTxStart: t.OnTxStart,
		OnTxEnd:   t.OnTxEnd,
		OnEnter:   t.OnEnter,
		OnExit:    t.OnExit,
		OnOpcode:  t.OnOpcode,
	}

	addStateGasHooks(t, hooks)

	return hooks
}

// frameTxType is the type of an EIP-8141 transaction, which erigon releases do not define yet.
const frameTxType = 0x06

// OnTxStart is called when a transaction starts.
func (t *StructLogTracer) OnTxStart(env *tracing.VMContext, txn types.Transaction, _ accounts.Address) {
	t.env = env
	t.frameTransaction = txn != nil && txn.Type() == frameTxType
}

// OnTxEnd is called when a transaction ends.
func (t *StructLogTracer) OnTxEnd(receipt *types.Receipt, err error) {
	if err != nil {
		if t.err == nil {
			t.err = err
		}

		return
	}

	// EIP-7778 note: Receipt.GasUsed is unchanged — it remains the post-refund value
	// (what the user pays). The EIP-7778 split only affects ExecutionResult (which now
	// has ReceiptGasUsed and BlockGasUsed). The Receipt struct's GasUsed field and its
	// derivation from CumulativeGasUsed are not affected.
	t.gasUsed = receipt.GasUsed
}

// isCallOpcode checks if the opcode is a CALL-family opcode that requires
// target address extraction.
//
// CALL-family opcodes: CALL, STATICCALL, DELEGATECALL, CALLCODE
// These are the only opcodes where execution-processor needs the target address
// (CallToAddress), which is at stack position len-2.
func isCallOpcode(op vm.OpCode) bool {
	switch op {
	case vm.CALL, vm.STATICCALL, vm.DELEGATECALL, vm.CALLCODE:
		return true
	default:
		return false
	}
}

// isCreateOpcode checks if the opcode is CREATE or CREATE2.
func isCreateOpcode(op vm.OpCode) bool {
	return op == vm.CREATE || op == vm.CREATE2
}

// OnOpcode captures each EVM opcode execution when erigon reports execution gas only.
func (t *StructLogTracer) OnOpcode(pc uint64, opcode byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
	t.captureOpcode(pc, opcode, mdgas.MdGas{Execution: gas}, cost, 0, scope, rData, depth, err)
}

// captureOpcode captures each EVM opcode execution. stateCost is the state gas the opcode charges, or
// refills when negative.
//
// OPTIMIZATION: Conditional stack capture
// Before: Full stack captured for every opcode (~52 allocs for 10-item stack)
// After: Only CallToAddress extracted for CALL-family opcodes (~3 allocs)
//
// The stack is only needed to extract CallToAddress for CALL, STATICCALL,
// DELEGATECALL, and CALLCODE opcodes. For all other opcodes (~95% of total),
// we skip stack processing entirely, eliminating allocations.
//
// OPTIMIZATION: Inline GasUsed computation
// GasUsed is computed as the gas difference between consecutive opcodes at the
// same depth level. This eliminates the post-processing pass in execution-processor.
// For opcodes that are last in their call context (before returning to parent),
// GasCost is used as fallback since we cannot compute across call boundaries.
//
// Performance improvement: ~17x faster per opcode, ~99% fewer allocations.
func (t *StructLogTracer) captureOpcode(pc uint64, opcode byte, gas mdgas.MdGas, cost uint64, stateCost int64, scope tracing.OpContext, rData []byte, depth int, err error) {
	op := vm.OpCode(opcode)

	// Compute GasUsed for the pending log at this depth before adding new log.
	currentGas := gas.Total() + uint64(t.stateGas.used)
	t.updatePendingGasUsed(depth, currentGas)

	// Resolve any pending CREATEs that have completed.
	// When execution returns to the CREATE's depth (or lower), the created address
	// is at the top of the current opcode's stack.
	t.resolvePendingCreates(depth, scope)

	log := execution.StructLog{
		PC:      uint32(pc),
		Op:      opcodeStrings[opcode], // O(1) array lookup vs map lookup
		Gas:     gas.Execution,
		GasCost: cost,
		GasUsed: cost, // Default to GasCost; updated by next opcode at same depth
		Depth:   uint64(depth),
	}

	// Capture memory size for all opcodes (zero-alloc: returns slice header).
	// Used downstream to compute memory expansion gas between consecutive opcodes.
	log.MemorySize = uint32(len(scope.MemoryData())) //nolint:gosec // memory size fits uint32

	// Sanitize gas values: they can never legitimately exceed available gas.
	// This handles two cases:
	// 1. Erigon's unsigned integer underflow bug in gas.go:callGas() where
	//    availableGas - base underflows when availableGas < base.
	// 2. Out-of-gas opcodes where Erigon reports the theoretical computed cost
	//    (e.g., 3.69 trillion for memory expansion) rather than actual gas consumed.
	//    For OOG opcodes, the actual gas consumed is at most the remaining gas.
	if log.GasCost > log.Gas {
		log.GasCost = log.Gas
	}

	if log.GasUsed > log.Gas {
		log.GasUsed = log.Gas
	}

	// OPTIMIZATION: Extract only CallToAddress for CALL-family opcodes.
	// This replaces full stack capture which allocated 3 objects per stack item.
	//
	// For CALL opcodes, the target address is at stack[len-2] per EVM spec:
	//   CALL:         gas, addr, value, argsOffset, argsLength, retOffset, retLength
	//   STATICCALL:   gas, addr, argsOffset, argsLength, retOffset, retLength
	//   DELEGATECALL: gas, addr, argsOffset, argsLength, retOffset, retLength
	//   CALLCODE:     gas, addr, value, argsOffset, argsLength, retOffset, retLength
	//
	// In all cases, addr is at position 1 from top (index len-2).
	if isCallOpcode(op) {
		stack := scope.StackData()

		if len(stack) > 1 {
			addr := &stack[len(stack)-2]
			addrBytes := addr.Bytes20()
			addrStr := "0x" + hex.EncodeToString(addrBytes[:])
			log.CallToAddress = &addrStr
		}

		// Capture whether CALL/CALLCODE transfers non-zero ETH value.
		// Value is at stack position len-3 for CALL and CALLCODE only.
		// Used downstream to normalize CALL gas for cold access detection.
		if (op == vm.CALL || op == vm.CALLCODE) && len(stack) > 2 {
			val := &stack[len(stack)-3]
			if !val.IsZero() {
				log.CallTransfersValue = true
			}
		}
	}

	// Capture size parameter for EXTCODECOPY (4th from top of stack).
	// Used downstream to compute copy cost for cold access detection.
	if op == vm.EXTCODECOPY {
		stack := scope.StackData()
		if len(stack) > 3 {
			size := &stack[len(stack)-4]
			log.ExtCodeCopySize = uint32(size.Uint64()) //nolint:gosec // size fits uint32
		}
	}

	// Capture return data if enabled
	if t.cfg.EnableReturnData && len(rData) > 0 {
		log.ReturnData = t.encodeReturnData(rData)
	}

	// Capture refund
	if t.env != nil {
		refund := getRefundValue(t.env.IntraBlockState)
		log.Refund = &refund
	}

	// Capture error
	if err != nil {
		errStr := err.Error()
		log.Error = &errStr
	}

	// Track this log as pending at current depth for GasUsed computation.
	logIdx := len(t.logs)
	t.logs = append(t.logs, log)
	t.setPending(depth, logIdx, currentGas)

	if stateCost != 0 && err == nil {
		t.stateGas.charge(op, logIdx, stateCost, scope)
	}

	t.lastCallIdx = -1
	if isCallOpcode(op) {
		t.lastCallIdx = logIdx
	}

	// Track CREATE/CREATE2 opcodes for address resolution.
	// The created address will be extracted when execution returns to this depth.
	if isCreateOpcode(op) {
		t.pendingCreates = append(t.pendingCreates, pendingCreate{
			logIndex: logIdx,
			depth:    depth,
		})
	}
}

// encodeReturnData encodes each return-data buffer once; it stays unchanged until the next call returns.
func (t *StructLogTracer) encodeReturnData(rData []byte) *string {
	if t.lastReturnDataHex == nil || len(rData) != len(t.lastReturnData) || &rData[0] != &t.lastReturnData[0] {
		encoded := hex.EncodeToString(rData)
		t.lastReturnData = rData
		t.lastReturnDataHex = &encoded
	}

	return t.lastReturnDataHex
}

// updatePendingGasUsed updates the GasUsed field for the pending log at the given depth.
// GasUsed = pendingGas - currentGas (the execution gas consumed by that opcode).
func (t *StructLogTracer) updatePendingGasUsed(depth int, currentGas uint64) {
	// Ensure pendingIdx has enough capacity for this depth.
	for len(t.pendingIdx) <= depth {
		t.pendingIdx = append(t.pendingIdx, -1)
		t.pendingGas = append(t.pendingGas, 0)
	}

	// Clear pending indices for deeper levels (we've returned from those calls).
	// Those logs keep their GasCost as GasUsed since we can't compute across boundaries.
	for d := len(t.pendingIdx) - 1; d > depth; d-- {
		t.pendingIdx[d] = -1
	}

	// Update GasUsed for pending log at current depth.
	if prevIdx := t.pendingIdx[depth]; prevIdx >= 0 && prevIdx < len(t.logs) {
		t.logs[prevIdx].GasUsed = t.pendingGas[depth] - currentGas
	}
}

// setPending sets the pending log for the given depth and the gas it started with.
// updatePendingGasUsed has made room for the depth.
func (t *StructLogTracer) setPending(depth, logIdx int, gas uint64) {
	t.pendingIdx[depth] = logIdx
	t.pendingGas[depth] = gas
}

// resolvePendingCreates resolves any pending CREATE/CREATE2 opcodes that have completed.
// When execution returns to the CREATE's depth (or lower), the created address (or 0 on
// failure) is at the top of the current opcode's stack.
func (t *StructLogTracer) resolvePendingCreates(currentDepth int, scope tracing.OpContext) {
	for len(t.pendingCreates) > 0 {
		last := t.pendingCreates[len(t.pendingCreates)-1]

		// CREATE completes when we see an opcode at the same depth or lower.
		if currentDepth <= last.depth {
			// Extract created address from top of stack.
			stack := scope.StackData()
			if len(stack) > 0 {
				addr := &stack[len(stack)-1]
				addrBytes := addr.Bytes20()
				addrStr := "0x" + hex.EncodeToString(addrBytes[:])
				t.logs[last.logIndex].CallToAddress = &addrStr
			}

			t.pendingCreates = t.pendingCreates[:len(t.pendingCreates)-1]
		} else {
			break
		}
	}
}

// OnEnter records a call into a precompile of the active fork on the CALL-family log that made
// it, which is the last log: the EVM enters the callee while executing that opcode. A
// transaction sent straight to a precompile (depth 0) is recorded as the root call. Any other
// call with no CALL log behind it (a frame transaction's frame) is not recorded.
func (t *StructLogTracer) OnEnter(depth int, _ byte, _ accounts.Address, to accounts.Address, precompile bool, input []byte, _ uint64, _ uint256.Int, _ []byte) {
	t.stateGas.enter(len(t.logs) - 1)

	if !precompile || (t.lastCallIdx < 0 && depth != 0) {
		return
	}

	call := &execution.PrecompileCall{
		InputSize: uint32(len(input)), //nolint:gosec // input is bounded by memory gas
		Input:     execution.KeepPrecompileInput(execution.Address(to.Value()), input),
	}

	if t.lastCallIdx < 0 {
		t.rootPrecompile = call

		return
	}

	t.pendingPrecompile = t.lastCallIdx
	t.lastCallIdx = -1
	t.logs[t.pendingPrecompile].Precompile = call
}

// OnExit is called when execution exits, when erigon reports execution gas only.
func (t *StructLogTracer) OnExit(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
	t.captureExit(depth, output, mdgas.MdGasUsage{Execution: gasUsed}, err, reverted)
}

// captureExit is called when execution exits. A call into a precompile exits with the precompile's
// error, which also covers a call that failed before the precompile ran.
func (t *StructLogTracer) captureExit(depth int, output []byte, gasUsed mdgas.MdGasUsage, err error, reverted bool) {
	t.lastCallIdx = -1

	rootDeposit := t.stateGas.exit(gasUsed.State, reverted)

	if depth != 0 {
		if t.pendingPrecompile >= 0 {
			call := t.logs[t.pendingPrecompile].Precompile
			call.Success = err == nil
			call.GasUsed = gasUsed.Execution
			t.pendingPrecompile = -1
		}

		return
	}

	if t.rootPrecompile != nil {
		t.rootPrecompile.Success = err == nil
		t.rootPrecompile.GasUsed = gasUsed.Execution
	}

	t.topLevel.exit(output, gasUsed.Execution, rootDeposit, params.Keccak256WordGas, err)
	t.settleBurnedGas(gasUsed.Execution, err)

	t.output = make([]byte, len(output))
	copy(t.output, output)
	t.err = err
}

// settleBurnedGas records the gas an Amsterdam transaction lost by failing with err, which no opcode's cost
// holds, so that its trace adds up to the frameGas its root frame used. The opcode that failed gets it. When
// none did, because a creation's code could not be stored or a precompile failed, it is top-level gas. The GasUsed
// of that opcode can exceed its Gas, which leaves out the state gas the transaction gets back and then loses.
func (t *StructLogTracer) settleBurnedGas(frameGas uint64, err error) {
	if !t.amsterdam || t.frameTransaction || err == nil || errors.Is(err, vm.ErrRuntimeOutOfGas) {
		return
	}

	burned := frameGas

	for i := range t.logs {
		if t.logs[i].Depth == 1 {
			burned -= t.logs[i].GasUsed
		}
	}

	codeNotStored := errors.Is(err, vm.ErrCodeStoreOutOfGas) || errors.Is(err, vm.ErrMaxCodeSizeExceeded) || errors.Is(err, vm.ErrInvalidCode)

	if len(t.logs) == 0 || codeNotStored {
		t.topLevel.total += burned

		return
	}

	t.logs[len(t.logs)-1].GasUsed += burned
}

// GetTraceTransaction returns the trace result in execution-processor format.
func (t *StructLogTracer) GetTraceTransaction() *execution.TraceTransaction {
	t.stateGas.settle(t.logs)

	trace := &execution.TraceTransaction{
		Gas:               t.gasUsed,
		Failed:            t.err != nil,
		PrecompilesTraced: true,
		RootPrecompile:    t.rootPrecompile,
		Structlogs:        t.logs,
	}

	if t.amsterdam {
		trace.Amsterdam = true
		trace.TopLevelGas = t.topLevel.total
		trace.TopLevelStateGas = t.topLevel.state

		if t.rootPrecompile != nil && t.rootPrecompile.Success {
			trace.TopLevelGas += t.rootPrecompile.GasUsed
		}
	}

	if len(t.output) > 0 {
		returnValue := hex.EncodeToString(t.output)
		trace.ReturnValue = &returnValue
	}

	return trace
}

// StructLogs returns the captured log entries.
func (t *StructLogTracer) StructLogs() []execution.StructLog {
	return t.logs
}

// Error returns the VM error captured by the trace.
func (t *StructLogTracer) Error() error {
	return t.err
}

// Output returns the VM return value captured by the trace.
func (t *StructLogTracer) Output() []byte {
	return t.output
}
