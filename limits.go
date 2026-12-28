package laze

import "math"

// Limits are what a render may spend (laze spec/template.md Cost). A render past a limit stops at the
// text, tag or expression that went past it. A check takes only Steps, and Bytes for each of its rules
// (laze spec/rules.md Cost).
type Limits struct {
	// Steps is the most steps, a measure of work that is the same on every machine: the
	// instructions a program runs, and what they pay for the values they read, write and copy in.
	Steps uint64
	// Bytes is the most bytes of the values a run builds, 8 for each argument of a render among
	// them, and the output of a define an expression calls. Before a render runs, it also bounds the
	// bytes each argument in memory spans. A run counts a larger limit as MaxLimitBytes.
	Bytes uint64
	// Output is the most bytes of a render's output.
	Output uint32
	// Depth is how deeply a render's define calls nest, counting the export it starts at, at most
	// lazeprogram.MaxDepth.
	Depth uint32
}

// MaxLimitBytes is the most Limits.Bytes may be, so every length a run builds fits a uint32.
const MaxLimitBytes = 1 << 28

// UntrustedLimits returns the limits for n bytes of values from an untrusted sender: 2^20 + 2^6 n steps,
// at most 2^64 - 1, 2^20 + 2^4 n bytes, at most MaxLimitBytes, 2^24 bytes of output, and a depth of 64.
func UntrustedLimits(n uint64) Limits {
	return Limits{
		Steps:  satAdd(satMul(n, 1<<6), 1<<20),
		Bytes:  min(satAdd(satMul(n, 1<<4), 1<<20), MaxLimitBytes),
		Output: 1 << 24,
		Depth:  64,
	}
}

func satMul(n, k uint64) uint64 {
	if n > math.MaxUint64/k {
		return math.MaxUint64
	}
	return n * k
}

func satAdd(a, b uint64) uint64 {
	if a+b < a {
		return math.MaxUint64
	}
	return a + b
}

// Spent is what checks and renders spent of their Limits.
type Spent struct {
	// Steps is the steps they took.
	Steps uint64
	// Bytes is the bytes of the values they built. A check's are the most that one rule built.
	Bytes uint64
}

// Add adds o to s.
func (s *Spent) Add(o Spent) {
	s.Steps += o.Steps
	s.Bytes += o.Bytes
}

// Limit is the limit that stopped a run: CostLimit for its steps, MemoryLimit for its bytes, or
// OutputLimit for its output. It is an error, which errors.As finds in the error of a check, a render or a
// call:
//
//	var limit laze.Limit
//	if errors.As(err, &limit) {
//		// The value takes too much work, and is not at fault otherwise.
//	}
type Limit string

const (
	// CostLimit is Limits.Steps.
	CostLimit Limit = "cost_limit"
	// MemoryLimit is Limits.Bytes.
	MemoryLimit Limit = "memory_limit"
	// OutputLimit is Limits.Output.
	OutputLimit Limit = "output_limit"
)

// Error returns the limit's name in the specification, such as "cost_limit".
func (l Limit) Error() string { return string(l) }
