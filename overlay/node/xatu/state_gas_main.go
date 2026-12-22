//go:build embedded && erigon_main

package xatu

import (
	"errors"

	"github.com/holiman/uint256"

	"github.com/ethpandaops/execution-processor/pkg/ethereum/execution"

	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
)

// stateGas follows a transaction's EIP-8037 state gas.
//
// Creating state costs state gas on top of execution gas, and undoing it hands the state gas back:
// an SSTORE that clears a slot the transaction created refills it, and so does a frame that reverts.
// The refill can land in another opcode, or another frame, than the charge, so the gas left can rise
// across an opcode. stateGas therefore keeps each charge with the opcode that made it and cancels it
// when it is refilled. What is left at the end is the state gas the transaction pays for.
type stateGas struct {
	entries []stateGasEntry
	used    int64 // net state gas of entries
	frames  []stateGasFrame
}

// stateGasEntry is a state-gas charge (positive) or refill (negative) of the opcode at index log. A
// refill carries the index of the opcode whose charge it cancels.
type stateGasEntry struct {
	log    int
	slot   *storageSlot // set for SSTORE
	amount int64
}

type storageSlot struct {
	address accounts.Address
	key     uint256.Int
}

// topLevelGas is what an Amsterdam transaction pays on top of its intrinsic gas outside any opcode
// (EIP-2780): its authorizations, the account it creates, loading a delegated recipient's code, and
// the code deposit of a contract creation. A transaction that fails gets some of it back.
type topLevelGas struct {
	total, state uint64

	exited bool // the root frame has ended
}

// exit ends the root frame, which used executionGas. deposit is the state gas of its code deposit, which
// also hashes the code at wordGas per word.
func (g *topLevelGas) exit(output []byte, executionGas uint64, deposit int64, wordGas uint64, err error) {
	g.exited = true

	switch {
	case errors.Is(err, vm.ErrRuntimeOutOfGas):
		// The transaction could not pay its charges before the root frame, which undoes them and burns its gas.
		g.total, g.state = executionGas, 0
	case err == nil && deposit > 0:
		g.total += uint64(deposit) + wordGas*vm.ToWordSize(uint64(len(output)))
		g.state += uint64(deposit)
	}
}

type stateGasFrame struct {
	entries int   // len(entries) when the frame started
	used    int64 // used when the frame started
	opener  int   // index of the opcode that opened the frame, -1 for the root frame
}

func (s *stateGas) add(entry stateGasEntry) {
	s.entries = append(s.entries, entry)
	s.used += entry.amount
}

// charge records the state gas the opcode at index log charged, or refilled when cost is negative.
// Only SSTORE refills state gas itself: it clears a slot the transaction created.
func (s *stateGas) charge(op vm.OpCode, log int, cost int64, scope tracing.OpContext) {
	if op != vm.SSTORE {
		s.add(stateGasEntry{log: log, amount: cost})

		return
	}

	stack := scope.StackData()
	slot := storageSlot{address: scope.Address(), key: stack[len(stack)-1]}

	if cost < 0 {
		s.refillSlot(slot, cost)

		return
	}

	s.add(stateGasEntry{log: log, slot: &slot, amount: cost})
}

// refillSlot cancels the charge for creating slot.
func (s *stateGas) refillSlot(slot storageSlot, amount int64) {
	charged := -1

	for i := len(s.entries) - 1; i >= 0; i-- {
		if e := &s.entries[i]; e.slot != nil && *e.slot == slot {
			charged = e.log

			break
		}
	}

	s.add(stateGasEntry{log: charged, slot: &slot, amount: amount})
}

func (s *stateGas) enter(opener int) {
	s.frames = append(s.frames, stateGasFrame{entries: len(s.entries), used: s.used, opener: opener})
}

// exit ends the current frame, whose net state gas the EVM reports as used. It returns the code deposit
// of the root frame, which no opcode opened.
func (s *stateGas) exit(used int64, reverted bool) (rootDeposit int64) {
	if len(s.frames) == 0 {
		return 0
	}

	frame := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]

	if !reverted {
		// The code deposit of a CREATE is charged after the frame's last opcode.
		deposit := used - (s.used - frame.used)
		if deposit <= 0 {
			return 0
		}

		if frame.opener < 0 {
			return deposit
		}

		s.add(stateGasEntry{log: frame.opener, amount: deposit})

		return 0
	}

	s.entries = s.entries[:frame.entries]
	s.used = frame.used

	// The account a failed CALL or CREATE would have created is not created either.
	if last := len(s.entries) - 1; last >= 0 && s.entries[last].log == frame.opener {
		s.used -= s.entries[last].amount
		s.entries = s.entries[:last]
	}

	return 0
}

// settle records the state gas each opcode still owes, and adds it to its GasUsed and to that of the calls
// around it. The logs come in with GasUsed holding execution gas only.
func (s *stateGas) settle(logs []execution.StructLog) {
	if len(s.entries) == 0 {
		return
	}

	owed := make(map[int]int64, len(s.entries))
	for _, e := range s.entries {
		owed[e.log] += e.amount
	}

	type openLog struct {
		log    int
		before int64 // state gas owed by the logs before this one
	}

	var (
		total int64
		open  []openLog
	)

	closeTo := func(depth uint64) {
		for len(open) > 0 && logs[open[len(open)-1].log].Depth >= depth {
			last := open[len(open)-1]
			open = open[:len(open)-1]
			logs[last.log].GasUsed += uint64(total - last.before)
		}
	}

	for i := range logs {
		closeTo(logs[i].Depth)

		open = append(open, openLog{log: i, before: total})
		total += owed[i]
		logs[i].StateGas = uint64(owed[i])
	}

	closeTo(0)

	s.entries = nil
}
