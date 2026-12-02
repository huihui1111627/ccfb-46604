package ipnet

import (
	"fmt"
	"math/big"
	"net/netip"
	"strings"
)

// Prefix is an IPv6-style CIDR block: an address plus a prefix length.
// Addr is always masked to Len bits.
type Prefix struct {
	Addr U128
	Len  uint8
}

func MustParsePrefix(s string) Prefix {
	p, err := ParsePrefix(s)
	if err != nil {
		panic(err)
	}
	return p
}

// ParsePrefix accepts forms like "2001:db8::/48".
func ParsePrefix(s string) (Prefix, error) {
	np, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil {
		return Prefix{}, err
	}
	np = np.Masked()
	var b [16]byte
	copy(b[:], np.Addr().AsSlice())
	return Prefix{Addr: U128FromBytes(b), Len: uint8(np.Bits())}, nil
}

// FromNetip builds a Prefix from a netip.Prefix.
func FromNetip(np netip.Prefix) Prefix {
	np = np.Masked()
	var b [16]byte
	copy(b[:], np.Addr().AsSlice())
	return Prefix{Addr: U128FromBytes(b), Len: uint8(np.Bits())}
}

// Netip converts back to a standard-library prefix.
func (p Prefix) Netip() netip.Prefix {
	addr := netip.AddrFrom16(p.Addr.Bytes())
	return netip.PrefixFrom(addr, int(p.Len)).Masked()
}

// String renders canonical compressed IPv6 notation, e.g. "2001:db8:0:1::/64".
func (p Prefix) String() string { return p.Netip().String() }

func (p Prefix) Equal(q Prefix) bool {
	return p.Len == q.Len && p.Addr.Equal(q.Addr)
}

// Masked returns a copy with host bits cleared.
func (p Prefix) Masked() Prefix {
	return Prefix{Addr: p.Addr.And(PrefixMask(uint(p.Len))), Len: p.Len}
}

// Contains reports whether p fully contains q (equality counts as containment).
func (p Prefix) Contains(q Prefix) bool {
	if q.Len < p.Len {
		return false
	}
	return p.Addr.Equal(q.Addr.And(PrefixMask(uint(p.Len))))
}

// Overlaps reports whether the two blocks share any address.
func (p Prefix) Overlaps(q Prefix) bool {
	return p.Contains(q) || q.Contains(p)
}

// Child returns the bit-th child (bit 0 or 1) at length p.Len+1.
func (p Prefix) Child(bit uint) Prefix {
	if p.Len >= 128 {
		panic("cannot split a /128")
	}
	addr := p.Addr
	if bit == 1 {
		addr = addr.Or(Size(127 - uint(p.Len)))
	}
	return Prefix{Addr: addr, Len: p.Len + 1}
}

// Parent returns the enclosing prefix of length p.Len-1.
func (p Prefix) Parent() Prefix {
	if p.Len == 0 {
		panic("no parent for /0")
	}
	return Prefix{Addr: p.Addr, Len: p.Len - 1}.Masked()
}

// AtBit returns the address bit at position idx (0 = most significant bit).
func (p Prefix) AtBit(idx uint) uint { return p.Addr.Bit(127 - idx) }

// SizeBig returns the number of addresses in the block as an exact big.Int.
func (p Prefix) SizeBig() *big.Int {
	return new(big.Int).Lsh(big.NewInt(1), uint(128-p.Len))
}

// SizeLog2 returns log2 of the block size, i.e. (128 - Len).
func (p Prefix) SizeLog2() uint { return uint(128 - p.Len) }

// SubPrefix returns the child block at newLen selected by index (the index
// occupies the bits between Len and newLen).
func (p Prefix) SubPrefix(index U128, newLen uint8) (Prefix, error) {
	if newLen < p.Len || newLen > 128 {
		return Prefix{}, fmt.Errorf("invalid sub-prefix length %d for %s", newLen, p)
	}
	shift := uint(128 - newLen)
	offset := index.Lsh(shift)
	return Prefix{Addr: p.Addr.Or(offset), Len: newLen}, nil
}

// SubIndex returns the index of p inside its ancestor of ancestorLen.
func (p Prefix) SubIndex(ancestorLen uint8) U128 {
	shift := uint(128 - p.Len)
	return p.Addr.Rsh(shift)
}
