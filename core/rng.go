package core

// DeterministicRNG is a small, self-contained, seedable generator so every
// simulation run (including packet drops) is reproducible bit-for-bit.
// It implements xorshift128+ plus convenience helpers.
type DeterministicRNG struct {
	state0 uint64
	state1 uint64
}

// NewRNG seeds from a single int64. A zero seed is remapped so that runs are
// never accidentally stuck on a degenerate state.
func NewRNG(seed int64) *DeterministicRNG {
	if seed == 0 {
		seed = int64(0x243f6a8885a308d3)
	}
	r := &DeterministicRNG{
		state0: uint64(seed) ^ 0x243f6a8885a308d3,
		state1: uint64(seed) ^ 0x13198a2e03707344,
	}
	// Warm up to diffuse the seed.
	for i := 0; i < 16; i++ {
		r.Uint64()
	}
	return r
}

// Uint64 returns the next pseudo-random uint64 (xorshift128+).
func (r *DeterministicRNG) Uint64() uint64 {
	x := r.state0
	y := r.state1
	r.state0 = y
	x ^= x << 23
	r.state1 = x ^ y ^ (x >> 17) ^ (y >> 26)
	return r.state1 + y
}

// Intn returns a value in [0, n). n must be positive.
func (r *DeterministicRNG) Intn(n int) int {
	if n <= 0 {
		panic("Intn bound must be positive")
	}
	return int(r.Uint64() % uint64(n))
}

// IntRange returns a value in [lo, hi].
func (r *DeterministicRNG) IntRange(lo, hi int) int {
	if hi < lo {
		lo, hi = hi, lo
	}
	return lo + r.Intn(hi-lo+1)
}

// Chance reports true with probability pct percent.
func (r *DeterministicRNG) Chance(pct int) bool {
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	return r.Intn(100) < pct
}

// Pick returns one element of choices.
func (r *DeterministicRNG) Pick(choices []string) string {
	if len(choices) == 0 {
		return ""
	}
	return choices[r.Intn(len(choices))]
}

// Perm returns a shuffled copy of indices [0, n).
func (r *DeterministicRNG) Perm(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	for i := n - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		out[i], out[j] = out[j], out[i]
	}
	return out
}
