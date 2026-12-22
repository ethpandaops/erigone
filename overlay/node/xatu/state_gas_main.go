//go:build embedded && erigon_main

package xatu

import (
	"github.com/holiman/uint256"

	"github.com/ethpandaops/execution-processor/pkg/ethereum/execution"

	"github.com/erigontech/erigon/execution/types/accounts"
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

type stateGasFrame struct {
	entries int   // len(entries) when the frame started
	used    int64 // used when the frame started
	opener  int   // index of the opcode that opened the frame, -1 for the root frame
}

func (s *stateGas) add(entry stateGasEntry) {
	s.entries = append(s.entries, entry)
	s.used += entry.amount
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

// exit ends the current frame, whose net state gas the EVM reports as used.
func (s *stateGas) exit(used int64, reverted bool) {
	if len(s.frames) == 0 {
		return
	}

	frame := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]

	if !reverted {
		// The code deposit of a CREATE is charged after the frame's last opcode.
		if deposit := used - (s.used - frame.used); deposit > 0 && frame.opener >= 0 {
			s.add(stateGasEntry{log: frame.opener, amount: deposit})
		}

		return
	}

	s.entries = s.entries[:frame.entries]
	s.used = frame.used

	// The account a failed CALL or CREATE would have created is not created either.
	if last := len(s.entries) - 1; last >= 0 && s.entries[last].log == frame.opener {
		s.used -= s.entries[last].amount
		s.entries = s.entries[:last]
	}
}

// settle adds the state gas each opcode still owes to its GasUsed, and to that of the calls around it. The
// logs come in with GasUsed holding execution gas only.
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
	}

	closeTo(0)

	s.entries = nil
}
