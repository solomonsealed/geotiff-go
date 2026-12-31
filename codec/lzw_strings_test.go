package codec

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// The decoder copies strings out of what it has written, eight bytes at a time. Blocks
// of every length, and runs in which a string repeats itself, must not show it.
func TestLZWStrings(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 2000 {
		period := 1 + rng.IntN(20)
		block := make([]byte, 1+rng.IntN(12000))
		for i := range block {
			switch {
			case i < period || rng.IntN(200) == 0:
				block[i] = byte(rng.Uint32())
			default:
				block[i] = block[i-period]
			}
		}
		enc := lzwEncode(nil, block)
		// Also only the start of the block, which ends inside a string.
		for _, n := range []int{len(block), 1 + rng.IntN(len(block)), max(len(block)-rng.IntN(10), 1)} {
			dst := make([]byte, n, n+8)
			after := dst[n : n+8]
			copy(after, "untouch!")
			if err := lzwDecode(dst, enc); err != nil {
				t.Fatalf("%d of %d bytes with period %d: %v", n, len(block), period, err)
			}
			if !bytes.Equal(dst, block[:n]) {
				t.Fatalf("%d of %d bytes with period %d: wrong bytes", n, len(block), period)
			}
			if string(after) != "untouch!" {
				t.Fatalf("%d of %d bytes with period %d: wrote past the block", n, len(block), period)
			}
		}
	}
}
