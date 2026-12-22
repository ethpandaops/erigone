//go:build embedded && erigon_main

package xatu

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/execution-processor/pkg/processor/transaction/structlog_agg"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/hexutil"
	chainspec "github.com/erigontech/erigon/execution/chain/spec"
	erigontypes "github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/vm"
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
				key, err := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
				require.NoError(t, err)

				root := common.HexToAddress("0x00000000000000000000000000000000c0ffee00")
				doc := readHoodiReplay(t, hoodiStateGasReplay)
				doc.Prestate = erigontypes.GenesisAlloc{
					crypto.PubkeyToAddress(key.PublicKey): {Balance: big.NewInt(1e18)},
					root:                                  {Balance: big.NewInt(100), Code: append(tt.root, stop)},
					child:                                 {Balance: big.NewInt(0), Code: append(tt.child, stop)},
				}

				signer := erigontypes.MakeSigner(chainspec.Hoodi.Config, doc.Header.Number.Uint64(), doc.Header.Time)
				txn, err := erigontypes.SignTx(&erigontypes.DynamicFeeTransaction{
					CommonTx: erigontypes.CommonTx{GasLimit: gasLimit, To: &root},
					ChainID:  *uint256.MustFromBig(chainspec.Hoodi.Config.ChainID.ToBig()),
					FeeCap:   *doc.Header.BaseFee,
				}, *signer, key)
				require.NoError(t, err)

				var raw hexBuffer
				require.NoError(t, txn.MarshalBinary(&raw))
				doc.RawTransaction, doc.TransactionHash = hexutil.Encode(raw), txn.Hash().Hex()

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
