package verifier

import (
	"encoding/hex"
	"testing"
)

func TestSRPMatchesReferenceVectors(t *testing.T) {
	private := make([]byte, 32)
	for i := range private {
		private[i] = byte(i + 1)
	}
	b, _ := hex.DecodeString("4794288acbb59b38d9dc59c35bcee7eef4257251fd6f1da0a102d560e2c42a4b9492c2f327d7bd3f4595de0e72c4bc9ad20954d72e1b746e79cde735a45bbb4c30fef82369195ce77377f508ea711d2ec8b851b23818ab70c6c1a1d60f489bef80c3d0dc645c259a28512826ee8aa9e20e649bee8d94ce3dc25800c755e5e5319a522ee18d063373a4b0655d54cb88dd9b9c7bc4b2b94c7e86c4eb15b9347d57da7fe483dc4f953bb4e950568f58841f33d28fb35b0c2a14f73d36b4fa6d663f057085e3e0d0ef7f16d819d5873bef91f3728b0166fac9e5d95d8eb2f56fe7d9a87038fdf409b2f0ad3a7a8f2e30f6180dd7b4afd91c446f876a3b65f575129a")
	salt, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	vectors := map[string][2]string{"s2k": {"50be8e020f67bc54ab8a1f35fff07b518a5c1a53195043683f663d54ca3982f2", "6bf6ca2f6ef62de391c4a31ae3e248406bd4e0716cd96df8703e9c322a4b735b"}, "s2k_fo": {"066adc29206fe3bd50d08e60f4f0cc4486ef284552eaa2a1a28d033debb05a6f", "9323897452308fcb185a69018a12d6acf33e0b2bb44918d01a8ba57c3ae26643"}}
	for protocol, want := range vectors {
		c, e := newSRPPrivate("user@example.com", "Pässw0rd!", private)
		if e != nil {
			t.Fatal(e)
		}
		m1, e := c.processChallenge(salt, b, 2048, protocol)
		if e != nil {
			t.Fatal(e)
		}
		if hex.EncodeToString(m1) != want[0] || hex.EncodeToString(c.m2) != want[1] {
			t.Fatalf("%s mismatch m1=%x m2=%x", protocol, m1, c.m2)
		}
	}
}
func TestMockPoolPersistsDevice(t *testing.T) {
	root := t.TempDir()
	p, e := NewPool(Config{Root: root, Capacity: 1, Mock: true})
	if e != nil {
		t.Fatal(e)
	}
	l, e := p.Acquire(t.Context(), nil)
	if e != nil {
		t.Fatal(e)
	}
	l.Close()
	p2, e := NewPool(Config{Root: root, Capacity: 1, Mock: true})
	if e != nil {
		t.Fatal(e)
	}
	if p2.Snapshot().Registered != 1 {
		t.Fatalf("snapshot=%+v", p2.Snapshot())
	}
}
