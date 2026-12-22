//go:build race

package config

// raceOn: the race detector slows the pure sweeps (redaction, scan, oracle
// comparisons) about 24x and finds little in them, so they sample (CI also runs
// them without -race).
const raceOn = true
