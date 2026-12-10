//go:build embedded && erigon_main

package xatu

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/execution-processor/pkg/clickhouse"
	"github.com/ethpandaops/execution-processor/pkg/ethereum"
	"github.com/ethpandaops/execution-processor/pkg/ethereum/execution"
	"github.com/ethpandaops/execution-processor/pkg/processor/transaction/structlog_agg"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/log/v3"
	"github.com/erigontech/erigon/db/datadir"
	"github.com/erigontech/erigon/db/kv/temporal/temporaltest"
	"github.com/erigontech/erigon/db/state/execctx"
	"github.com/erigontech/erigon/db/state/execctx/execctxapi"
	"github.com/erigontech/erigon/execution/chain"
	chainspec "github.com/erigontech/erigon/execution/chain/spec"
	"github.com/erigontech/erigon/execution/tests/testutil"
	erigontypes "github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
	"github.com/erigontech/erigon/rpc/rpchelper"
)

// mainnetPrecompilesReplay is mainnet tx 0x35eaca3e (block 26501946): ten sha256, two modexp and one bn256
// pairing STATICCALL, with geth's callTracer record of each call.
const mainnetPrecompilesReplay = "structlog_replay_mainnet_precompiles_fixture.json.gz"

type precompileReplay struct {
	TransactionIndex int                      `json:"transactionIndex"`
	TransactionHash  string                   `json:"transactionHash"`
	Transaction      json.RawMessage          `json:"transaction"`
	Header           erigontypes.Header       `json:"header"`
	Prestate         erigontypes.GenesisAlloc `json:"prestate"`
	PrecompileCalls  []struct {
		To      string `json:"to"`
		GasUsed string `json:"gasUsed"`
		Input   string `json:"input"`
		Error   string `json:"error"`
	} `json:"precompileCalls"`
}

// TestPrecompileCallsReplayMatchCallTracer replays a mainnet transaction through the StructLogTracer and
// requires each precompile frame to carry what geth's callTracer recorded for that call: its outcome, its
// gas, its input size and, for modexp, its input.
func TestPrecompileCallsReplayMatchCallTracer(t *testing.T) {
	doc := readPrecompileReplay(t)

	txn, err := erigontypes.UnmarshalTransactionFromJSON(doc.Transaction)
	require.NoError(t, err)
	require.Equal(t, doc.TransactionHash, txn.Hash().Hex())

	frames := replayPrecompileFrames(t, &doc.Header, doc.Prestate, txn)
	require.Len(t, frames, len(doc.PrecompileCalls))

	for i, call := range doc.PrecompileCalls {
		input, err := hex.DecodeString(strings.TrimPrefix(call.Input, "0x"))
		require.NoError(t, err)

		gasUsed, err := strconv.ParseUint(strings.TrimPrefix(call.GasUsed, "0x"), 16, 64)
		require.NoError(t, err)

		frame := frames[i]
		require.Equal(t, call.To, *frame.TargetAddress, "call %d", i)
		require.NotNil(t, frame.Precompile, "call %d", i)
		require.Equal(t, call.Error == "", frame.Precompile.Success, "call %d", i)
		require.Equal(t, gasUsed, frame.Gas, "call %d", i)
		require.Equal(t, uint32(len(input)), frame.Precompile.InputSize, "call %d", i)

		if call.To == "0x0000000000000000000000000000000000000005" {
			require.Equal(t, input, frame.Precompile.Input, "call %d", i)
		} else {
			require.Nil(t, frame.Precompile.Input, "call %d", i)
		}
	}
}

// TestPrecompileCallsFollowFork runs a contract that calls bn256Add with a point off the curve, which
// fails and consumes the gas it was given, P-256 verification (0x100), modexp, identity with value
// the contract cannot pay, and sha256 by DELEGATECALL, before and after Osaka. Before Osaka 0x100 is
// an empty account.
func TestPrecompileCallsFollowFork(t *testing.T) {
	doc := readPrecompileReplay(t)

	modexpInput := make([]byte, 99)
	modexpInput[31], modexpInput[63], modexpInput[95] = 1, 1, 1
	modexpInput[96], modexpInput[97], modexpInput[98] = 2, 3, 5

	code := asmCode(
		asmMstore(0x00, 1), asmMstore(0x20, 1),
		asmStaticCall(0x06, 0x00, 0x80, 0x600, 0x40),
		asmStaticCall(0x100, 0x100, 0xa0, 0x600, 0x20),
		asmMstore(0x300, 1), asmMstore(0x320, 1), asmMstore(0x340, 1), asmMstore8(0x360, 2), asmMstore8(0x361, 3), asmMstore8(0x362, 5),
		asmStaticCall(0x05, 0x300, 99, 0x600, 1),
		asmCall(0x04, 1, 0x00, 4, 0x600, 4),
		asmDelegateCall(0x02, 0x00, 0x20, 0x600, 0x20),
	)

	key, err := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	require.NoError(t, err)

	sender := crypto.PubkeyToAddress(key.PublicKey)
	contract := common.HexToAddress("0x00000000000000000000000000000000c0ffee00")
	prestate := erigontypes.GenesisAlloc{
		sender:   {Balance: big.NewInt(1e18)},
		contract: {Balance: big.NewInt(0), Code: code},
	}

	type want struct {
		precompile *execution.PrecompileCall
		gas        uint64
	}

	failedAdd := &execution.PrecompileCall{Success: false, GasUsed: callGas, InputSize: 0x80}
	unpaidIdentity := &execution.PrecompileCall{Success: false, InputSize: 4}
	sha256Call := &execution.PrecompileCall{Success: true, GasUsed: 72, InputSize: 0x20}

	osaka := *chainspec.Mainnet.Config.OsakaTime

	for name, tt := range map[string]struct {
		time  uint64
		calls map[string]want
	}{
		"osaka": {osaka, map[string]want{
			"0x0000000000000000000000000000000000000006": {precompile: failedAdd, gas: callGas},
			"0x0000000000000000000000000000000000000100": {precompile: &execution.PrecompileCall{Success: true, GasUsed: 6900, InputSize: 0xa0}, gas: 6900},
			"0x0000000000000000000000000000000000000005": {precompile: &execution.PrecompileCall{Success: true, GasUsed: 500, InputSize: 99, Input: modexpInput}, gas: 500},
			"0x0000000000000000000000000000000000000004": {precompile: unpaidIdentity},
			"0x0000000000000000000000000000000000000002": {precompile: sha256Call, gas: 72},
		}},
		"prague": {osaka - 1, map[string]want{
			"0x0000000000000000000000000000000000000006": {precompile: failedAdd, gas: callGas},
			"0x0000000000000000000000000000000000000100": {},
			"0x0000000000000000000000000000000000000005": {precompile: &execution.PrecompileCall{Success: true, GasUsed: 200, InputSize: 99, Input: modexpInput}, gas: 200},
			"0x0000000000000000000000000000000000000004": {precompile: unpaidIdentity},
			"0x0000000000000000000000000000000000000002": {precompile: sha256Call, gas: 72},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			header := erigontypes.CopyHeader(&doc.Header)
			header.Time = tt.time

			frames := replayFrames(t, header, prestate, signTestTx(t, header, key, contract, 1_000_000, nil))
			require.Zero(t, frames[0].ErrorCount, "replay failed")

			var called []string

			for _, frame := range frames {
				if frame.CallFrameID == 0 {
					continue
				}

				target := *frame.TargetAddress
				called = append(called, target)

				w, ok := tt.calls[target]
				require.True(t, ok, "unexpected frame to %s", target)

				require.Equal(t, w.precompile, frame.Precompile, target)
				require.Equal(t, w.gas, frame.Gas, target)
			}

			require.Len(t, called, len(tt.calls))
		})
	}
}

// TestTransactionToPrecompile sends transactions straight to precompiles, which run no opcodes, so only
// the root row can carry the call.
func TestTransactionToPrecompile(t *testing.T) {
	doc := readPrecompileReplay(t)

	key, err := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	require.NoError(t, err)

	prestate := erigontypes.GenesisAlloc{crypto.PubkeyToAddress(key.PublicKey): {Balance: big.NewInt(1e18)}}

	modexpInput := make([]byte, 99)
	modexpInput[31], modexpInput[63], modexpInput[95] = 1, 1, 1
	modexpInput[96], modexpInput[97], modexpInput[98] = 2, 3, 5

	offCurve := make([]byte, 0x80)
	offCurve[31], offCurve[63] = 1, 1

	osaka := *chainspec.Mainnet.Config.OsakaTime

	for name, tt := range map[string]struct {
		time uint64
		to   string
		data []byte
		want func(intrinsic uint64) *execution.PrecompileCall
	}{
		"modexp": {osaka, "0x05", modexpInput, func(uint64) *execution.PrecompileCall {
			return &execution.PrecompileCall{Success: true, GasUsed: 500, InputSize: 99, Input: modexpInput}
		}},
		"failed bn256Add takes all its gas": {osaka, "0x06", offCurve, func(intrinsic uint64) *execution.PrecompileCall {
			return &execution.PrecompileCall{Success: false, GasUsed: 100_000 - intrinsic, InputSize: 0x80}
		}},
		"0x100 before Osaka is an empty account": {osaka - 1, "0x0100", make([]byte, 160), func(uint64) *execution.PrecompileCall {
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			header := erigontypes.CopyHeader(&doc.Header)
			header.Time = tt.time

			frames := replayFrames(t, header, prestate, signTestTx(t, header, key, common.HexToAddress(tt.to), 100_000, tt.data))

			require.Len(t, frames, 1)
			require.NotNil(t, frames[0].IntrinsicGas)
			require.Equal(t, tt.want(*frames[0].IntrinsicGas), frames[0].Precompile)
		})
	}
}

func signTestTx(t *testing.T, header *erigontypes.Header, key *ecdsa.PrivateKey, to common.Address, gas uint64, data []byte) erigontypes.Transaction {
	t.Helper()

	signer := erigontypes.MakeSigner(chainspec.Mainnet.Config, header.Number.Uint64(), header.Time)
	txn, err := erigontypes.SignTx(&erigontypes.DynamicFeeTransaction{
		CommonTx: erigontypes.CommonTx{GasLimit: gas, To: &to, Data: data},
		ChainID:  *uint256.NewInt(1),
		FeeCap:   *header.BaseFee,
	}, *signer, key)
	require.NoError(t, err)

	return txn
}

func readPrecompileReplay(t *testing.T) *precompileReplay {
	t.Helper()

	f, err := os.Open(mainnetPrecompilesReplay)
	require.NoError(t, err)

	defer f.Close()

	zr, err := gzip.NewReader(f)
	require.NoError(t, err)

	defer zr.Close()

	var doc precompileReplay
	require.NoError(t, json.NewDecoder(zr).Decode(&doc))

	return &doc
}

// replayPrecompileFrames returns the summary rows of the frames that called a precompile, in call order.
func replayPrecompileFrames(t *testing.T, header *erigontypes.Header, prestate erigontypes.GenesisAlloc, txn erigontypes.Transaction) []structlog_agg.CallFrameRow {
	t.Helper()

	var out []structlog_agg.CallFrameRow

	frames := replayFrames(t, header, prestate, txn)
	require.Zero(t, frames[0].ErrorCount, "replay failed")

	for _, frame := range frames {
		if frame.Precompile != nil {
			out = append(out, frame)
		}
	}

	return out
}

// replayFrames executes txn against prestate on mainnet rules at header and returns its structlog_agg
// summary rows in frame order. The root row's error_count says whether the transaction failed.
func replayFrames(t *testing.T, header *erigontypes.Header, prestate erigontypes.GenesisAlloc, txn erigontypes.Transaction) []structlog_agg.CallFrameRow {
	t.Helper()

	ctx := context.Background()

	db := temporaltest.NewTestDB(t, datadir.New(t.TempDir()))

	tx, err := db.BeginTemporalRw(ctx)
	require.NoError(t, err)
	t.Cleanup(tx.Rollback)

	sd, err := execctx.NewSharedDomains(ctx, tx, log.New())
	require.NoError(t, err)
	t.Cleanup(sd.Close)

	_, err = testutil.MakePreStateInto(&chain.Rules{}, sd, tx, prestate, header.Number.Uint64())
	require.NoError(t, err)

	src := &replaySource{
		reader: rpchelper.NewLatestStateReader(sd.AsStateGetter(tx, execctxapi.StateGetterOptions{})),
		header: header,
		txn:    txn,
		cfg:    chainspec.Mainnet.Config,
	}

	logger := logrus.New()
	logger.SetLevel(logrus.WarnLevel)

	node := execution.NewEmbeddedNode(logger, "replay", src)
	pool := ethereum.NewPoolWithNodes(logger, "replay", []execution.Node{node}, nil)
	pool.Start(ctx)
	require.NoError(t, node.MarkReady(ctx))

	processor, err := structlog_agg.New(&structlog_agg.Dependencies{Log: logger, Pool: pool, Network: &ethereum.Network{Name: "mainnet"}},
		&structlog_agg.Config{Config: clickhouse.Config{Addr: "127.0.0.1:1"}, Enabled: true, Table: "replay"})
	require.NoError(t, err)

	signer := erigontypes.MakeSigner(src.cfg, header.Number.Uint64(), header.Time)

	rows, err := processor.ExtractCallFrames(ctx, replayBlock{number: header.Number.ToBig()}, newTransactionAdapter(txn, signer))
	require.NoError(t, err)

	var frames []structlog_agg.CallFrameRow

	for _, row := range rows {
		if row.Operation == "" {
			frames = append(frames, row)
		}
	}

	sortFrames(frames)

	return frames
}

// callGas is the gas the contract forwards to each call.
const callGas = 100_000

func asmCode(parts ...[]byte) []byte {
	var code []byte

	for _, p := range parts {
		code = append(code, p...)
	}

	return append(code, byte(vm.STOP))
}

func asmPush(v uint64) []byte {
	b := new(big.Int).SetUint64(v).Bytes()
	if len(b) == 0 {
		b = []byte{0}
	}

	return append([]byte{byte(vm.PUSH1) + byte(len(b)-1)}, b...)
}

func asmMstore(offset, value uint64) []byte {
	return append(append(asmPush(value), asmPush(offset)...), byte(vm.MSTORE))
}

func asmMstore8(offset, value uint64) []byte {
	return append(append(asmPush(value), asmPush(offset)...), byte(vm.MSTORE8))
}

func asmStaticCall(addr, argsOffset, argsLength, retOffset, retLength uint64) []byte {
	var code []byte

	for _, v := range []uint64{retLength, retOffset, argsLength, argsOffset, addr} {
		code = append(code, asmPush(v)...)
	}

	return append(append(code, asmPush(callGas)...), byte(vm.STATICCALL), byte(vm.POP))
}

func asmCall(addr, value, argsOffset, argsLength, retOffset, retLength uint64) []byte {
	var code []byte

	for _, v := range []uint64{retLength, retOffset, argsLength, argsOffset, value, addr} {
		code = append(code, asmPush(v)...)
	}

	return append(append(code, asmPush(callGas)...), byte(vm.CALL), byte(vm.POP))
}

func asmDelegateCall(addr, argsOffset, argsLength, retOffset, retLength uint64) []byte {
	var code []byte

	for _, v := range []uint64{retLength, retOffset, argsLength, argsOffset, addr} {
		code = append(code, asmPush(v)...)
	}

	return append(append(code, asmPush(callGas)...), byte(vm.DELEGATECALL), byte(vm.POP))
}

// TestPrecompileEnterWithoutCall enters a precompile the way an EIP-8141 frame transaction does on
// erigon main, with no CALL opcode behind it: first before any opcode, then after a frame that ended on
// STOP. Neither may panic or attach the call to an opcode that did not make it.
func TestPrecompileEnterWithoutCall(t *testing.T) {
	tracer := NewStructLogTracer(StructLogConfig{})
	sha256 := accounts.InternAddress(common.HexToAddress("0x02"))

	tracer.OnEnter(1, byte(vm.CALL), accounts.Address{}, sha256, true, []byte{1}, 100_000, uint256.Int{}, nil)
	tracer.OnExit(1, nil, 72, nil, false)

	tracer.OnOpcode(0, byte(vm.STOP), 100_000, 0, newMockOpContext(0), nil, 1, nil)
	tracer.OnExit(1, nil, 0, nil, false)

	tracer.OnEnter(1, byte(vm.CALL), accounts.Address{}, sha256, true, []byte{1}, 100_000, uint256.Int{}, nil)
	tracer.OnExit(1, nil, 72, nil, false)

	for i, log := range tracer.StructLogs() {
		require.Nil(t, log.Precompile, "log %d %s", i, log.Op)
	}
}
