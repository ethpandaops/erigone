//go:build embedded && !erigon_main

package xatu

import "github.com/erigontech/erigon/execution/chain"

// v3.3.10 schedules Amsterdam on no network.
func isAmsterdam(*chain.Rules) bool { return false }

func setAmsterdamGas(map[string]uint64) {}
