//go:build embedded && erigon_main

package xatu

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/execution-processor/pkg/processor/transaction/structlog_agg"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/hexutil"
	"github.com/erigontech/erigon/execution/chain"
	chainspec "github.com/erigontech/erigon/execution/chain/spec"
	"github.com/erigontech/erigon/execution/protocol"
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/protocol/params"
	erigonstate "github.com/erigontech/erigon/execution/state"
	erigontypes "github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
	"github.com/erigontech/erigon/execution/vm/evmtypes"
)

// hoodiStateGasReplay is hoodi tx 0x2cd61671 (block 4219719, Amsterdam): one call sets an allowance, which
// creates a storage slot, and a later call spends it, which clears the slot and refills its state gas.
const hoodiStateGasReplay = "structlog_replay_hoodi_state_gas_fixture.json.gz"

// frameOpcode is an opcode's row in a call frame.
type frameOpcode struct {
	frame  uint32
	opcode string
}

// TestStateGasRefilledByLaterCall requires the gas of a hoodi transaction to stay with the opcodes that
// used it. The transaction used 139,835 gas before its refund, 21,192 of it intrinsic, and no state gas.
func TestStateGasRefilledByLaterCall(t *testing.T) {
	doc := readHoodiReplay(t, hoodiStateGasReplay)
	src := newAmsterdamReplaySource(t, doc)
	rows := extractReplayRows(t, src, src.txn, doc)

	require.Equal(t, uint64(139_835), src.gas)

	gas := opcodeGas(rows.frames)

	require.Equal(t, uint64(9_300), gas[frameOpcode{0, "CALL"}])
	require.Equal(t, uint64(6_100), gas[frameOpcode{0, "STATICCALL"}])
	require.Equal(t, uint64(10_100), gas[frameOpcode{4, "SSTORE"}], "creates the slot, refilled later")
	require.Equal(t, uint64(10_200), gas[frameOpcode{5, "SSTORE"}], "clears the slot")

	requireGasAddsUp(t, rows.frames, 139_835-21_192)
}

// TestStateGasByOpcode runs contracts that create and undo state on Amsterdam rules.
func TestStateGasByOpcode(t *testing.T) {
	const (
		newSlot    = 64 * 1530
		newAccount = 120 * 1530

		// Execution gas of the opcodes, from EIP-8038.
		coldSlot     = 2_100 + 10_000
		warmSlot     = 100
		coldAccount  = 3_000
		callValue    = 9_000 // CALL_VALUE less the stipend, which the callee hands back
		createAccess = 12_000

		intrinsic = 15_000
	)

	var (
		child = common.HexToAddress("0x00000000000000000000000000000000c0ffee01")
		empty = uint64(0xdead_beef)
		stop  = byte(vm.STOP)
	)

	sstore := func(slot, value uint64) []byte {
		return append(append(asmPush(value), asmPush(slot)...), byte(vm.SSTORE))
	}
	call := func(op vm.OpCode, addr, value uint64) []byte {
		code := []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0)}
		if op == vm.CALL {
			code = append(code, asmPush(value)...)
		}

		return append(append(code, asmPush(addr)...), byte(vm.GAS), byte(op), byte(vm.POP))
	}
	// create deploys the code initcode returns. initcode fits in one word.
	create := func(initcode ...byte) []byte {
		code := append([]byte{byte(vm.PUSH1) + byte(len(initcode)-1)}, initcode...)
		code = append(code, byte(vm.PUSH0), byte(vm.MSTORE))
		code = append(code, asmPush(uint64(len(initcode)))...)
		code = append(code, asmPush(uint64(32-len(initcode)))...)

		return append(code, byte(vm.PUSH0), byte(vm.CREATE), byte(vm.POP))
	}
	join := func(parts ...[]byte) []byte {
		var code []byte
		for _, p := range parts {
			code = append(code, p...)
		}

		return code
	}
	revert := []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)}
	childAddr := new(big.Int).SetBytes(child[:]).Uint64()

	for name, tt := range map[string]struct {
		root, child []byte
		want        map[frameOpcode]uint64
	}{
		"slot kept": {
			root: sstore(1, 1),
			want: map[frameOpcode]uint64{{0, "SSTORE"}: coldSlot + newSlot},
		},
		"slot cleared in the same frame": {
			root: join(sstore(1, 1), sstore(1, 0)),
			want: map[frameOpcode]uint64{{0, "SSTORE"}: coldSlot + warmSlot},
		},
		"slot cleared by a child and created again": {
			root:  join(sstore(1, 1), call(vm.DELEGATECALL, childAddr, 0), sstore(1, 2)),
			child: sstore(1, 0),
			want: map[frameOpcode]uint64{
				{0, "SSTORE"}:       coldSlot + 10_000 + warmSlot + newSlot,
				{0, "DELEGATECALL"}: coldAccount,
				{1, "SSTORE"}:       warmSlot,
			},
		},
		"slot created with the state gas of a cleared one": {
			root:  join(sstore(1, 1), call(vm.DELEGATECALL, childAddr, 0)),
			child: join(sstore(1, 0), sstore(2, 1)),
			want: map[frameOpcode]uint64{
				{0, "SSTORE"}:       coldSlot,
				{0, "DELEGATECALL"}: coldAccount,
				{1, "SSTORE"}:       warmSlot + coldSlot + newSlot,
			},
		},
		"slot created by a frame that reverts": {
			root:  call(vm.CALL, childAddr, 0),
			child: join(sstore(1, 1), revert),
			want: map[frameOpcode]uint64{
				{0, "CALL"}:   coldAccount,
				{1, "SSTORE"}: coldSlot,
			},
		},
		"slot cleared by a frame that reverts": {
			root:  join(sstore(1, 1), call(vm.DELEGATECALL, childAddr, 0)),
			child: join(sstore(1, 0), sstore(2, 1), revert),
			want: map[frameOpcode]uint64{
				{0, "SSTORE"}:       coldSlot + newSlot,
				{0, "DELEGATECALL"}: coldAccount,
				{1, "SSTORE"}:       warmSlot + coldSlot,
			},
		},
		"account created by a value transfer": {
			root: call(vm.CALL, empty, 1),
			want: map[frameOpcode]uint64{{0, "CALL"}: coldAccount + callValue + newAccount},
		},
		"value transfer the caller cannot pay": {
			root: call(vm.CALL, empty, 1_000),
			want: map[frameOpcode]uint64{{0, "CALL"}: coldAccount + callValue},
		},
		"contract created": {
			// Returns 32 zero bytes, which cost 6 gas to hash and 1,530 state gas a byte.
			root: create(byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN)),
			want: map[frameOpcode]uint64{{0, "CREATE"}: createAccess + 2 + 6 + newAccount + 32*1530},
		},
		"contract creation that reverts": {
			root: create(byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)),
			want: map[frameOpcode]uint64{{0, "CREATE"}: createAccess + 2},
		},
		"account created by a self-destruct": {
			root:  call(vm.CALL, childAddr, 1),
			child: append(asmPush(empty), byte(vm.SELFDESTRUCT)),
			want: map[frameOpcode]uint64{
				{0, "CALL"}:         coldAccount + callValue,
				{1, "SELFDESTRUCT"}: 5_000 + coldAccount + 9_000 + newAccount,
			},
		},
	} {
		// Above 2^24 gas the transaction starts with a state-gas reservoir, and state gas leaves gas_left alone.
		for pool, gasLimit := range map[string]uint64{"gas left": 1_000_000, "reservoir": 1<<24 + 1_000_000} {
			t.Run(name+"/"+pool, func(t *testing.T) {
				root := common.HexToAddress("0x00000000000000000000000000000000c0ffee00")
				doc := signedReplay(t, erigontypes.GenesisAlloc{
					root:  {Balance: big.NewInt(100), Code: append(tt.root, stop)},
					child: {Balance: big.NewInt(0), Code: append(tt.child, stop)},
				}, &erigontypes.DynamicFeeTransaction{CommonTx: erigontypes.CommonTx{GasLimit: gasLimit, To: &root}})

				src := newAmsterdamReplaySource(t, doc)
				rows := extractReplayRows(t, src, src.txn, doc)
				require.False(t, src.failed)

				gas := opcodeGas(rows.frames)
				for row, want := range tt.want {
					require.Equal(t, want, gas[row], "%v", row)
				}

				requireGasAddsUp(t, rows.frames, src.gas-intrinsic)
			})
		}
	}
}

// signedReplay is a transaction of ours on top of prestate, in a Hoodi block.
func signedReplay(t *testing.T, prestate erigontypes.GenesisAlloc, tx *erigontypes.DynamicFeeTransaction) *hoodiReplay {
	t.Helper()

	key, err := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	require.NoError(t, err)

	doc := readHoodiReplay(t, hoodiStateGasReplay)
	doc.Prestate = prestate
	doc.Prestate[crypto.PubkeyToAddress(key.PublicKey)] = erigontypes.GenesisAccount{Balance: big.NewInt(1e18)}

	signer := erigontypes.MakeSigner(chainspec.Hoodi.Config, doc.Header.Number.Uint64(), doc.Header.Time)
	tx.ChainID = *uint256.MustFromBig(chainspec.Hoodi.Config.ChainID.ToBig())
	tx.FeeCap = *doc.Header.BaseFee
	txn, err := erigontypes.SignTx(tx, *signer, key)
	require.NoError(t, err)

	var raw hexBuffer
	require.NoError(t, txn.MarshalBinary(&raw))
	doc.RawTransaction, doc.TransactionHash = hexutil.Encode(raw), txn.Hash().Hex()

	return doc
}

// TestFailedTransactionGasMatchesChain requires a failed transaction's rows to hold all the gas it was charged:
// what it burned by failing on the opcode that failed, or outside its opcodes when none did.
func TestFailedTransactionGasMatchesChain(t *testing.T) {
	var (
		empty    = common.HexToAddress("0x00000000000000000000000000000000deadbeef")
		contract = common.HexToAddress("0x00000000000000000000000000000000c0ffee00")
		child    = common.HexToAddress("0x00000000000000000000000000000000c0ffee01")
		ecAdd    = common.HexToAddress("0x06")
	)

	// Both read memory far out: one cannot pay for it, the other can and then reverts.
	outOfGas := []byte{byte(vm.PUSH4), 0xff, 0xff, 0xff, 0xff, byte(vm.MLOAD)}
	revert := []byte{byte(vm.PUSH2), 0xff, 0xff, byte(vm.MLOAD), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)}

	// The transactions below can pay each slot's execution gas, but not the state gas of the last one.
	newSlot := func(slot byte) []byte { return []byte{byte(vm.PUSH1), 1, byte(vm.PUSH1), slot, byte(vm.SSTORE)} }
	callChild := append(append(bytes.Repeat([]byte{byte(vm.PUSH0)}, 5), asmPush(0xc0ffee01)...), byte(vm.GAS), byte(vm.CALL))
	payEmpty := append(append(bytes.Repeat([]byte{byte(vm.PUSH0)}, 4), byte(vm.PUSH1), 1), append(asmPush(0xdeadbeef), byte(vm.GAS), byte(vm.CALL))...)
	deploy := func(size uint64) []byte { return append(asmPush(size), byte(vm.PUSH0), byte(vm.RETURN)) }

	call := func(gasLimit uint64) *erigontypes.DynamicFeeTransaction {
		return &erigontypes.DynamicFeeTransaction{CommonTx: erigontypes.CommonTx{GasLimit: gasLimit, To: &contract}}
	}
	creation := func(gasLimit uint64, initcode []byte) *erigontypes.DynamicFeeTransaction {
		return &erigontypes.DynamicFeeTransaction{CommonTx: erigontypes.CommonTx{GasLimit: gasLimit, Data: initcode}}
	}

	for name, tt := range map[string]struct {
		tx      *erigontypes.DynamicFeeTransaction
		code    []byte
		failed  string // the opcode that failed, which holds the burned gas
		outside bool   // no opcode failed, so the burned gas is outside them. The simulator does not count it there.
	}{
		"creation out of gas, its account paid from gas left":      {tx: creation(1_000_000, outOfGas), failed: "MLOAD"},
		"creation out of gas, its account paid from the reservoir": {tx: creation(1<<24+1_000_000, outOfGas), failed: "MLOAD"},
		"creation out of gas, its account paid from both":          {tx: creation(1<<24+100_000, outOfGas), failed: "MLOAD"},
		"creation that reverts":                                    {tx: creation(1_000_000, revert)},
		"creation out of gas before it starts":                     {tx: creation(150_000, outOfGas)},
		"transfer to a new account out of gas": {tx: &erigontypes.DynamicFeeTransaction{
			CommonTx: erigontypes.CommonTx{GasLimit: 150_000, To: &empty, Value: *uint256.NewInt(1)},
		}},

		"slot out of state gas":                           {tx: call(100_000), code: newSlot(1), failed: "SSTORE"},
		"slot out of state gas after another":             {tx: call(200_000), code: append(newSlot(1), newSlot(2)...), failed: "SSTORE"},
		"slot out of state gas after one made by a child": {tx: call(200_000), code: append(callChild, newSlot(2)...), failed: "SSTORE"},
		"out of gas after a slot paid from both":          {tx: call(1<<24 + 50_000), code: append(append(newSlot(1), asmMstore(4_800_000, 1)...), newSlot(2)...), failed: "MSTORE"},
		"new account out of state gas":                    {tx: call(150_000), code: payEmpty, failed: "CALL"},
		"invalid opcode":                                  {tx: call(200_000), code: append(newSlot(1), byte(vm.INVALID)), failed: "INVALID"},
		"bad jump":                                        {tx: call(200_000), code: append(newSlot(1), byte(vm.PUSH0), byte(vm.JUMP)), failed: "JUMP"},

		"creation that cannot pay for its code":                     {tx: creation(300_000, deploy(1_000)), outside: true},
		"creation that cannot pay for its code after a slot":        {tx: creation(400_000, append(newSlot(1), deploy(1_000)...)), outside: true},
		"creation that cannot pay for its code, from the reservoir": {tx: creation(1<<24+100_000, deploy(20_000)), outside: true},
		"creation of too much code":                                 {tx: creation(1<<24+110_000_000, deploy(65_537)), outside: true},
		"creation of code that starts with 0xef":                    {tx: creation(400_000, append(asmMstore8(0, 0xef), deploy(1)...)), outside: true},
		"creation out of gas returning its code":                    {tx: creation(1_000_000, deploy(10_000_000)), failed: "RETURN"},

		"precompile that fails": {tx: &erigontypes.DynamicFeeTransaction{
			CommonTx: erigontypes.CommonTx{GasLimit: 100_000, To: &ecAdd, Data: bytes.Repeat([]byte{1}, 128)},
		}, outside: true},
	} {
		t.Run(name, func(t *testing.T) {
			doc := signedReplay(t, erigontypes.GenesisAlloc{
				contract: {Balance: big.NewInt(100), Code: append(tt.code, byte(vm.STOP))},
				child:    {Balance: big.NewInt(0), Code: append(newSlot(1), byte(vm.STOP))},
			}, tt.tx)
			src := newAmsterdamReplaySource(t, doc)
			rows := extractReplayRows(t, src, src.txn, doc).frames
			root := rootRow(t, rows)

			require.True(t, src.failed)
			require.Equal(t, src.gas, *root.IntrinsicGas+root.GasCumulative)
			require.Zero(t, *root.StateGas)

			topLevel := root.GasCumulative
			for _, row := range rows {
				if row.Operation != "" {
					topLevel -= row.Gas
				}
			}

			if tt.failed != "" {
				require.Greater(t, opcodeGas(rows)[frameOpcode{0, tt.failed}], src.gas/2, "gas of the failed opcode")
			}

			result, _ := simulate(t, src, nil)
			require.Equal(t, src.gas, result.GasUsed)

			if tt.outside {
				require.Greater(t, topLevel, src.gas/4)
				require.Less(t, opcodeGas(rows)[frameOpcode{0, "RETURN"}], src.gas/10, "gas of the opcode that ended the creation")
			} else {
				require.Equal(t, topLevel, result.TopLevelGas)
			}
		})
	}
}

// frameTransaction is an EIP-8141 transaction, which only erigon main defines.
type frameTransaction struct{ erigontypes.Transaction }

func (frameTransaction) Type() byte { return 0x06 }

// TestFailedFrameTransactionKeepsOpcodeGas ends a transaction of two frames the way erigon main does: each frame
// ends at depth 0, then the transaction does, with the gas of its receipt and the error of the frame that failed.
func TestFailedFrameTransactionKeepsOpcodeGas(t *testing.T) {
	tracer := NewStructLogTracer(StructLogConfig{})
	tracer.amsterdam = true
	hooks := tracer.Hooks()

	hooks.OnTxStart(nil, frameTransaction{}, accounts.Address{})
	tracer.OnEnter(0, byte(vm.CALL), accounts.Address{}, accounts.Address{}, false, nil, 0, uint256.Int{}, nil)

	for _, frame := range []struct {
		op   vm.OpCode
		cost uint64
		err  error
	}{{vm.INVALID, 0, vm.ErrOutOfGas}, {vm.JUMPDEST, 1, nil}} {
		tracer.OnEnter(0, byte(vm.CALL), accounts.Address{}, accounts.Address{}, false, nil, 50_000, uint256.Int{}, nil)
		tracer.OnOpcode(0, byte(frame.op), 50_000, frame.cost, newMockOpContext(0), nil, 1, frame.err)
		tracer.OnExit(0, nil, 50_000, frame.err, frame.err != nil)
	}

	tracer.OnExit(0, nil, 71_000, vm.ErrOutOfGas, false)

	logs := tracer.GetTraceTransaction().Structlogs
	require.Len(t, logs, 2)
	require.Equal(t, uint64(1), logs[1].GasUsed, "the last opcode ran in the frame that succeeded")
}

// newAmsterdamReplaySource replays on Hoodi with Amsterdam active, which erigon before v3.8.3 does not
// schedule there.
func newAmsterdamReplaySource(t *testing.T, doc *hoodiReplay) *replaySource {
	t.Helper()

	amsterdam := doc.Header.Time
	cfg := *chainspec.Hoodi.Config
	cfg.AmsterdamTime = &amsterdam

	src := newHoodiReplaySource(t, doc)
	src.cfg = &cfg

	return src
}

type hexBuffer []byte

func (b *hexBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)

	return len(p), nil
}

func rootRow(t *testing.T, rows []structlog_agg.CallFrameRow) structlog_agg.CallFrameRow {
	t.Helper()

	for _, row := range rows {
		if row.CallFrameID == 0 && row.Operation == "" {
			return row
		}
	}

	t.Fatal("no root row")

	return structlog_agg.CallFrameRow{}
}

func opcodeGas(rows []structlog_agg.CallFrameRow) map[frameOpcode]uint64 {
	gas := make(map[frameOpcode]uint64, len(rows))
	for _, row := range rows {
		gas[frameOpcode{row.CallFrameID, row.Operation}] = row.Gas
	}

	return gas
}

// requireGasAddsUp requires the gas of the opcode rows, and that of the frame rows, to add up to the gas
// the transaction's execution used.
func requireGasAddsUp(t *testing.T, rows []structlog_agg.CallFrameRow, want uint64) {
	t.Helper()

	var opcodes, frames uint64

	for _, row := range rows {
		require.LessOrEqual(t, row.Gas, want, "frame %d %s", row.CallFrameID, row.Operation)
		require.LessOrEqual(t, row.GasCumulative, want, "frame %d %s", row.CallFrameID, row.Operation)

		if row.Operation == "" {
			frames += row.Gas
		} else {
			opcodes += row.Gas
		}
	}

	require.Equal(t, want, rootRow(t, rows).GasCumulative, "root frame")
	require.Equal(t, want, opcodes, "opcode rows")
	require.Equal(t, want, frames, "frame rows")
}

// hoodiAmsterdamReplays holds hoodi transactions from after Amsterdam, with the gas the chain charged them.
const hoodiAmsterdamReplays = "structlog_replay_hoodi_amsterdam_fixture.json.gz"

type amsterdamReplay struct {
	hoodiReplay

	ReceiptGasUsed   uint64 `json:"receiptGasUsed"`
	ExecutionGasUsed uint64 `json:"executionGasUsed"` // as the block counts it, before the refund
	StateGasUsed     uint64 `json:"stateGasUsed"`
	GasRefund        uint64 `json:"gasRefund"`
}

func readAmsterdamReplays(t *testing.T) map[string]*amsterdamReplay {
	t.Helper()

	f, err := os.Open(hoodiAmsterdamReplays)
	require.NoError(t, err)
	defer f.Close()

	zr, err := gzip.NewReader(f)
	require.NoError(t, err)

	var docs []*amsterdamReplay
	require.NoError(t, json.NewDecoder(zr).Decode(&docs))

	replays := make(map[string]*amsterdamReplay, len(docs))
	for _, doc := range docs {
		replays[doc.TransactionHash[:10]] = doc
	}

	return replays
}

// TestTopLevelGasMatchesChain requires a transaction's rows to hold all the gas the chain charged it, with
// what it paid outside its opcodes on the root row.
func TestTopLevelGasMatchesChain(t *testing.T) {
	replays := readAmsterdamReplays(t)

	for hash, want := range map[string]struct{ intrinsic, topLevel, topLevelState uint64 }{
		"0x5399fdc0": {21_000, 183_600, 183_600},             // sends value to a new account
		"0x856f4571": {39_140, 9_000 + 218_790, 218_790},     // an authorization by a new account, and an access list
		"0x9a3f5744": {24_158, 6 + 183_600 + 1_530, 185_130}, // creates a contract of one byte
		"0xb8074511": {15_064, 3_000, 0},                     // calls ecrecover
		"0xfec0ec6c": {0, 3_000, 0},                          // calls the code its sender delegates to
		"0x2cd61671": {21_192, 0, 0},                         // creates a slot and clears it
	} {
		t.Run(hash, func(t *testing.T) {
			doc := replays[hash]
			src := newAmsterdamReplaySource(t, &doc.hoodiReplay)
			rows := extractReplayRows(t, src, src.txn, &doc.hoodiReplay).frames
			root := rootRow(t, rows)

			if want.intrinsic != 0 {
				require.Equal(t, want.intrinsic, *root.IntrinsicGas)
			}

			require.Equal(t, doc.ReceiptGasUsed+doc.GasRefund, *root.IntrinsicGas+root.GasCumulative, "gas before the refund")

			topLevel, topLevelState := root.GasCumulative, uint64(0)

			var state uint64

			for _, row := range rows {
				switch {
				case row.Operation != "":
					topLevel -= row.Gas
					topLevelState -= *row.StateGas
				default:
					state += *row.StateGas
					topLevelState += *row.StateGas

					if row.CallFrameID != 0 && row.OpcodeCount == 0 {
						topLevel -= row.Gas // a precompile an opcode called
					}
				}
			}

			require.Equal(t, doc.StateGasUsed, state, "state gas")
			require.Equal(t, want.topLevel, topLevel, "top-level gas")
			require.Equal(t, want.topLevelState, topLevelState, "top-level state gas")
		})
	}
}

func replayBlockContext(header *erigontypes.Header, cfg *chain.Config) evmtypes.BlockContext {
	return protocol.NewEVMBlockContext(header, func(uint64) (common.Hash, error) { return common.Hash{}, nil }, nil, accounts.InternAddress(header.Coinbase), cfg)
}

// simulate runs a replay through the simulator.
func simulate(t *testing.T, src *replaySource, schedule *CustomGasSchedule) (*executionResult, map[string]TracerBreakdown) {
	t.Helper()

	result, tracer, err := simulateUntil(t.Context(), t, src, schedule)
	require.NoError(t, err)
	require.NoError(t, result.ApplyErr)

	result.TopLevelGas = tracer.GetTopLevelGas()

	return result, tracer.GetRawBreakdown()
}

func simulateUntil(ctx context.Context, t *testing.T, src *replaySource, schedule *CustomGasSchedule) (*executionResult, *SimulationTracer, error) {
	t.Helper()

	blockCtx := replayBlockContext(src.header, src.cfg)
	rules := blockCtx.Rules(src.cfg)
	signer := erigontypes.MakeSigner(src.cfg, src.header.Number.Uint64(), src.header.Time)

	msg, err := src.txn.AsMessage(*signer, src.header.BaseFee, rules)
	require.NoError(t, err)
	msg.SetCheckNonce(false)

	tracer := NewSimulationTracer(schedule)
	result, err := (&Service{}).simulateMessage(ctx, erigonstate.New(src.reader), blockCtx, protocol.NewEVMTxContext(msg), msg, rules, src.cfg, schedule, tracer, false)

	return result, tracer, err
}

func breakdownGas(breakdown map[string]TracerBreakdown) uint64 {
	var gas uint64
	for _, b := range breakdown {
		gas += b.Gas
	}

	return gas
}

// TestSimulationMatchesChain requires a simulation without overrides to charge what the chain did, and its
// breakdown to add up to it.
func TestSimulationMatchesChain(t *testing.T) {
	for hash, doc := range readAmsterdamReplays(t) {
		t.Run(hash, func(t *testing.T) {
			src := newAmsterdamReplaySource(t, &doc.hoodiReplay)
			result, breakdown := simulate(t, src, nil)

			require.Equal(t, doc.ReceiptGasUsed, result.GasUsed)
			require.Equal(t, doc.ExecutionGasUsed, result.BlockExecutionGas)
			require.Equal(t, doc.StateGasUsed, result.BlockStateGas)
			require.Equal(t, doc.ReceiptGasUsed+doc.GasRefund, result.IntrinsicGas+result.TopLevelGas+breakdownGas(breakdown))

			// Passing every parameter at the value the schedule lists for the fork changes nothing.
			blockCtx := replayBlockContext(src.header, src.cfg)
			listed, _ := simulate(t, src, GasScheduleForRules(blockCtx.Rules(src.cfg)))
			require.Equal(t, result, listed)
		})
	}
}

// TestSimulationOverridesAmsterdamPrices requires each parameter Amsterdam added or repriced to change the
// gas of a transaction that pays it.
func TestSimulationOverridesAmsterdamPrices(t *testing.T) {
	replays := readAmsterdamReplays(t)

	for _, tt := range []struct {
		hash, key string
		value     uint64
		want      int64 // change in gas before the refund
	}{
		{"0x5399fdc0", vm.GasKeyStateByte, 1_000, -530 * 120},
		{"0x9a3f5744", vm.GasKeyStateByte, 1_000, -530 * 121},
		{"0x856f4571", vm.GasKeyStateByte, 0, -218_790},
		{"0xfec0ec6c", vm.GasKeyStateByte, 1_531, 128},
		{"0xfec0ec6c", vm.GasKeyCallCold, 3_010, 0},
		{"0x2cd61671", vm.GasKeySstoreWrite, 10_001, 0},
		{"0x5399fdc0", vm.GasKeyTxBase, 12_001, 1},
		{"0x5399fdc0", vm.GasKeyTxCall, 3_001, 1},
		{"0x5399fdc0", vm.GasKeyTxValue, 6_001, 1},
		{"0x9a3f5744", vm.GasKeyTxCreateBase, 24_001, 1},
		{"0x9a3f5744", vm.GasKeyKeccak256Word, 7, 1}, // hashes the one word of code it deploys
		{"0x856f4571", vm.GasKeyTxAuthCost, 7_817, 1},
		{"0x856f4571", vm.GasKeyTxAccessListAddr, 2_901, 1},
		{"0x856f4571", vm.GasKeyTxAccessListKey, 2_001, 3},
		{"0x856f4571", vm.GasKeyTxFloorPerToken, 17, 4 * (20 + 3*32)},
	} {
		t.Run(tt.hash+" "+tt.key, func(t *testing.T) {
			src := newAmsterdamReplaySource(t, &replays[tt.hash].hoodiReplay)
			defaults, before := simulate(t, src, nil)
			result, after := simulate(t, src, &CustomGasSchedule{Overrides: map[string]uint64{tt.key: tt.value}})

			got := int64(result.IntrinsicGas+result.TopLevelGas+breakdownGas(after)) - int64(defaults.IntrinsicGas+defaults.TopLevelGas+breakdownGas(before))

			if tt.want == 0 {
				require.Positive(t, got)
			} else {
				require.Equal(t, tt.want, got)
			}
		})
	}
}

// TestSimulationStopsWithItsContext runs a loop that costs nothing, which only the context can end.
func TestSimulationStopsWithItsContext(t *testing.T) {
	doc := &readAmsterdamReplays(t)["0x2cd61671"].hoodiReplay
	contract := *newAmsterdamReplaySource(t, doc).txn.GetTo()

	account := doc.Prestate[contract]
	account.Code = []byte{byte(vm.JUMPDEST), byte(vm.PUSH0), byte(vm.JUMP)}
	doc.Prestate[contract] = account
	src := newAmsterdamReplaySource(t, doc)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_, _, err := simulateUntil(ctx, t, src, &CustomGasSchedule{Overrides: map[string]uint64{"JUMPDEST": 0, "PUSH0": 0, "JUMP": 0}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestBlockGasSummary requires a block's gas to be the larger of its two dimensions from Amsterdam, and the
// sum of its receipts before.
func TestBlockGasSummary(t *testing.T) {
	var before, after BlockGasSummary

	for _, tx := range []executionResult{
		{GasUsed: 30, BlockExecutionGas: 35, BlockStateGas: 0},
		{GasUsed: 100, BlockExecutionGas: 20, BlockStateGas: 80},
	} {
		before.add(&tx)

		tx.Amsterdam = true
		after.add(&tx)
	}

	require.Equal(t, BlockGasSummary{GasUsed: 130}, before)
	require.Equal(t, BlockGasSummary{GasUsed: 80, ExecutionGasUsed: 55, StateGasUsed: 80}, after)
}

// TestGasScheduleFollowsFork requires the schedule to list the prices of the block's fork.
func TestGasScheduleFollowsFork(t *testing.T) {
	src := newAmsterdamReplaySource(t, readHoodiReplay(t, hoodiStateGasReplay))
	parameters := func(header *erigontypes.Header) map[string]GasParameter {
		blockCtx := replayBlockContext(header, src.cfg)

		return GasScheduleResponseForRules(blockCtx.Rules(src.cfg)).Parameters
	}

	parent := erigontypes.CopyHeader(src.header)
	parent.Time--

	before, after := parameters(parent), parameters(src.header)

	for key, want := range map[string][2]uint64{
		"SLOAD_COLD":             {2_100, 2_100},
		"SSTORE_SET":             {20_000, 0},
		"SSTORE_RESET":           {5_000, 0},
		"SSTORE_WRITE":           {0, 10_000},
		"STATE_BYTE":             {0, 1_530},
		"CALL_COLD":              {2_600, 3_000},
		"CALL_VALUE_XFER":        {9_000, 11_300},
		"CALL_NEW_ACCOUNT":       {25_000, 0},
		"CREATE":                 {32_000, 12_000},
		"CREATE2":                {32_000, 12_000},
		"CREATE_DATA":            {200, 0},
		"CREATE_BY_SELFDESTRUCT": {25_000, 9_000},
		"EXTCODESIZE":            {100, 200},
		"EXTCODECOPY":            {100, 200},
		"BALANCE":                {100, 100},
		"TX_BASE":                {21_000, 12_000},
		"TX_CREATE_BASE":         {53_000, 24_000},
		"TX_CALL":                {0, 3_000},
		"TX_VALUE":               {0, 6_000},
		"TX_DATA_NONZERO":        {16, 16},
		"TX_ACCESS_LIST_ADDR":    {2_400, 2_900},
		"TX_ACCESS_LIST_KEY":     {1_900, 2_000},
		"TX_FLOOR_PER_TOKEN":     {10, 16},
		"TX_AUTH_COST":           {25_000, 7_816},
	} {
		require.Equal(t, want, [2]uint64{before[key].Value, after[key].Value}, key)

		_, listedBefore := before[key]
		_, listedAfter := after[key]
		// The two charges EIP-2780 adds are listed at 0 before the fork, where a schedule can price them too.
		addedCharge := key == vm.GasKeyTxCall || key == vm.GasKeyTxValue
		require.Equal(t, [2]bool{want[0] != 0 || addedCharge, want[1] != 0}, [2]bool{listedBefore, listedAfter}, key)
	}
}

// TestCustomIntrinsicGasMatchesErigon requires the overridable intrinsic gas to equal erigon's own on both
// sides of the fork when the overrides are the defaults.
func TestCustomIntrinsicGasMatchesErigon(t *testing.T) {
	schedule := &vm.GasSchedule{Overrides: map[string]uint64{vm.GasKeyTxDataZero: params.TxDataZeroGas}}

	for _, amsterdam := range []bool{false, true} {
		for _, data := range [][]byte{nil, {0}, {1, 0, 2}, make([]byte, 33), bytes.Repeat([]byte{7}, 64)} {
			for shape := range 5 {
				for _, lens := range [][3]uint64{{}, {1, 0, 0}, {2, 5, 0}, {0, 0, 3}, {1, 2, 1}} {
					args := mdgas.IntrinsicGasCalcArgs{
						Data: data, AccessListLen: lens[0], StorageKeysLen: lens[1], AuthorizationsLen: lens[2],
						IsContractCreation: shape == 0, IsSelfTransfer: shape == 1 || shape == 2, HasValue: shape == 2 || shape == 3,
						IsEIP2: true, IsEIP2028: true, IsEIP3860: true, IsEIP7623: true,
						IsEIP7976: amsterdam, IsEIP7981: amsterdam, IsEIP2780: amsterdam,
					}
					want, overflow := mdgas.IntrinsicGas(args)
					require.False(t, overflow)

					gas, floor := vm.CalcCustomIntrinsicGas(schedule, data, lens[0], lens[1], args.IsContractCreation,
						true, true, true, true, lens[2], args.IsSelfTransfer, args.HasValue, amsterdam)
					require.Equal(t, want, mdgas.IntrinsicGasCalcResult{ExecutionGas: gas, FloorGasCost: floor}, "%+v", args)
				}
			}
		}
	}
}
