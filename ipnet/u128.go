// Package ipnet provides 128-bit unsigned integer arithmetic used for
// IPv6-style prefix math. Everything is value-based (no allocations on the
// hot paths) and fully deterministic.
package ipnet

// U128 is an unsigned 128-bit integer stored as two big-endian 64-bit words.
type U128 struct {
	Hi, Lo uint64
}

func U128From64(v uint64) U128 { return U128{Hi: 0, Lo: v} }

// U128FromBytes reads 16 bytes (an IPv6 address) into a U128.
func U128FromBytes(b [16]byte) U128 {
	return U128{
		Hi: uint64(b[0])<<56 | uint64(b[1])<<48 | uint64(b[2])<<40 | uint64(b[3])<<32 |
			uint64(b[4])<<24 | uint64(b[5])<<16 | uint64(b[6])<<8 | uint64(b[7]),
		Lo: uint64(b[8])<<56 | uint64(b[9])<<48 | uint64(b[10])<<40 | uint64(b[11])<<32 |
			uint64(b[12])<<24 | uint64(b[13])<<16 | uint64(b[14])<<8 | uint64(b[15]),
	}
}

func (u U128) Bytes() [16]byte {
	var b [16]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(u.Hi >> (56 - 8*i))
		b[8+i] = byte(u.Lo >> (56 - 8*i))
	}
	return b
}

func (u U128) IsZero() bool { return u.Hi == 0 && u.Lo == 0 }

func (u U128) Equal(v U128) bool { return u.Hi == v.Hi && u.Lo == v.Lo }

func (u U128) Less(v U128) bool {
	if u.Hi != v.Hi {
		return u.Hi < v.Hi
	}
	return u.Lo < v.Lo
}

func (u U128) Add(v U128) U128 {
	lo := u.Lo + v.Lo
	carry := uint64(0)
	if lo < u.Lo {
		carry = 1
	}
	return U128{Hi: u.Hi + v.Hi + carry, Lo: lo}
}

// Add64 returns u + v.
func (u U128) Add64(v uint64) U128 { return u.Add(U128{Lo: v}) }

// Sub returns u - v; callers must ensure u >= v.
func (u U128) Sub(v U128) U128 {
	borrow := uint64(0)
	if u.Lo < v.Lo {
		borrow = 1
	}
	return U128{Hi: u.Hi - v.Hi - borrow, Lo: u.Lo - v.Lo}
}

// And returns the bitwise AND.
func (u U128) And(v U128) U128 { return U128{Hi: u.Hi & v.Hi, Lo: u.Lo & v.Lo} }

// Or returns the bitwise OR.
func (u U128) Or(v U128) U128 { return U128{Hi: u.Hi | v.Hi, Lo: u.Lo | v.Lo} }

// Not returns the bitwise complement.
func (u U128) Not() U128 { return U128{Hi: ^u.Hi, Lo: ^u.Lo} }

// Lsh shifts left by n bits (0 <= n <= 128).
func (u U128) Lsh(n uint) U128 {
	switch {
	case n == 0:
		return u
	case n >= 128:
		return U128{}
	case n >= 64:
		return U128{Hi: u.Lo << (n - 64), Lo: 0}
	default:
		return U128{
			Hi: (u.Hi << n) | (u.Lo >> (64 - n)),
			Lo: u.Lo << n,
		}
	}
}

// Rsh shifts right by n bits (0 <= n <= 128).
func (u U128) Rsh(n uint) U128 {
	switch {
	case n == 0:
		return u
	case n >= 128:
		return U128{}
	case n >= 64:
		return U128{Hi: 0, Lo: u.Hi >> (n - 64)}
	default:
		return U128{
			Hi: u.Hi >> n,
			Lo: (u.Lo >> n) | (u.Hi << (64 - n)),
		}
	}
}

// Bit returns the n-th bit, where bit 127 is the most significant and
// bit 0 is the least significant.
func (u U128) Bit(n uint) uint {
	if n >= 64 {
		return uint((u.Hi >> (n - 64)) & 1)
	}
	return uint((u.Lo >> n) & 1)
}

// Mask returns a host mask with the low n bits set.
func Mask(n uint) U128 {
	switch {
	case n == 0:
		return U128{}
	case n >= 128:
		return U128{Hi: ^uint64(0), Lo: ^uint64(0)}
	case n > 64:
		return U128{Hi: ^uint64(0), Lo: ^uint64(0) >> (128 - n)}
	default:
		return U128{Hi: 0, Lo: ^uint64(0) >> (64 - n)}
	}
}

// PrefixMask returns a network mask with the top n bits set.
func PrefixMask(n uint) U128 {
	if n == 0 {
		return U128{}
	}
	return U128{Hi: ^uint64(0), Lo: ^uint64(0)}.Lsh(128 - n)
}

// Size returns 2^n as U128; only valid for n <= 127.
func Size(n uint) U128 { return U128{Lo: 1}.Lsh(n) }
