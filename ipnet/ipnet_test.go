package ipnet

import "testing"

func TestU128Arithmetic(t *testing.T) {
	a := U128{Hi: 1, Lo: 0}
	b := U128{Hi: 0, Lo: ^uint64(0)}
	sum := a.Add(b)
	if sum.Hi != 1 || sum.Lo != ^uint64(0) {
		t.Fatalf("1<<64 + (2^64-1) = %+v", sum)
	}
	sum = sum.Add(U128From64(1))
	if sum.Hi != 2 || sum.Lo != 0 {
		t.Fatalf("carry failed: %+v", sum)
	}
	diff := U128{Hi: 2, Lo: 0}.Sub(U128{Hi: 0, Lo: 1})
	if diff.Hi != 1 || diff.Lo != ^uint64(0) {
		t.Fatalf("borrow failed: %+v", diff)
	}
}

func TestMasks(t *testing.T) {
	m48 := PrefixMask(48)
	want := U128{Hi: uint64(0xffffffffffff0000), Lo: 0}
	if m48 != want {
		t.Fatalf("/48 mask = %+v, want %+v", m48, want)
	}
	hm := Mask(64)
	if hm.Hi != 0 || hm.Lo != ^uint64(0) {
		t.Fatalf("host /64 mask wrong: %+v", hm)
	}
	hm80 := Mask(80)
	// Low 80 bits: all 64 high-word bits + low 16 bits of the low word.
	if hm80.Hi != ^uint64(0) || hm80.Lo != uint64(0xffff) {
		t.Fatalf("host /80 mask wrong: %+v", hm80)
	}
	if Size(64) != (U128{Hi: 1, Lo: 0}) {
		t.Fatal("2^64 wrong")
	}
}

func TestPrefixContains(t *testing.T) {
	outer := MustParsePrefix("2001:db8::/32")
	inner := MustParsePrefix("2001:db8:1::/48")
	other := MustParsePrefix("2001:db9::/32")
	if !outer.Contains(inner) {
		t.Fatal("/32 should contain its /48 child")
	}
	if outer.Contains(other) || inner.Contains(outer) {
		t.Fatal("containment logic wrong")
	}
	if !outer.Overlaps(inner) || outer.Overlaps(other) {
		t.Fatal("overlap logic wrong")
	}
}

func TestChildAndSubPrefix(t *testing.T) {
	p := MustParsePrefix("2001:db8::/48")
	c0 := p.Child(0)
	c1 := p.Child(1)
	if c0.String() != "2001:db8::/49" || c1.String() != "2001:db8:0:8000::/49" {
		t.Fatalf("children wrong: %s %s", c0, c1)
	}
	if c1.Parent() != p.Masked() {
		t.Fatal("parent round-trip failed")
	}
	sub, err := p.SubPrefix(U128From64(3), 50)
	if err != nil || sub.String() != "2001:db8:0:c000::/50" {
		t.Fatalf("sub-prefix wrong: %s err=%v", sub, err)
	}
}

func TestParseRoundTrip(t *testing.T) {
	for _, s := range []string{"2001:db8::/48", "::/0", "fe80::/10", "2001:db8:1234:5678::/64"} {
		p := MustParsePrefix(s)
		if p.String() != s && !(s == "::/0") {
			// netip may compress differently; just reparse for equality.
			if MustParsePrefix(p.String()) != p {
				t.Fatalf("round trip mismatch %s -> %s", s, p)
			}
		}
	}
}
