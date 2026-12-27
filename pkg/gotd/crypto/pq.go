package crypto

import (
	"encoding/binary"
	"io"
	"math/big"
	"math/bits"

	"github.com/go-faster/errors"
)

// DecomposePQ decomposes pq into prime factors such that p < q.
func DecomposePQ(pq *big.Int, randSource io.Reader) (p, q *big.Int, err error) {
	if pq == nil || pq.Sign() <= 0 {
		return nil, nil, errors.New("pq is not a composite number")
	}
	if !pq.IsUint64() {
		return nil, nil, errors.New("pq is too large")
	}

	n := pq.Uint64()
	if n <= 1 || pq.ProbablyPrime(20) {
		return nil, nil, errors.New("pq is not a composite number")
	}
	if n%2 == 0 {
		return big.NewInt(2), new(big.Int).SetUint64(n >> 1), nil
	}

	nInv := n
	for range 5 {
		nInv *= 2 - n*nInv
	}

	const (
		batchSize = 128
		maxR      = 1 << 20
	)
	var buf [16]byte
	for attempt := uint64(0); ; attempt++ {
		if _, err := io.ReadFull(randSource, buf[:]); err != nil {
			return nil, nil, err
		}
		c := ((binary.LittleEndian.Uint64(buf[:8]) + attempt) % (n - 1)) + 1
		y := (binary.LittleEndian.Uint64(buf[8:]) + attempt) % n
		prod := uint64(1)
		g := uint64(1)
		var x, ys uint64
		for r := 1; g == 1 && r <= maxR; r <<= 1 {
			x = y
			for range r {
				y = addMod64(mulMont64(y, y, n, nInv), c, n)
			}
			for k := 0; k < r && g == 1; k += batchSize {
				ys = y
				m := min(batchSize, r-k)
				for range m {
					y = addMod64(mulMont64(y, y, n, nInv), c, n)
					var diff uint64
					if x > y {
						diff = x - y
					} else {
						diff = y - x
					}
					prod = mulMont64(prod, diff, n, nInv)
				}
				g = gcd64(prod, n)
			}
		}
		if g == n {
			for {
				ys = addMod64(mulMont64(ys, ys, n, nInv), c, n)
				var diff uint64
				if x > ys {
					diff = x - ys
				} else {
					diff = ys - x
				}
				g = gcd64(diff, n)
				if g > 1 {
					break
				}
			}
		}
		if g > 1 && g < n {
			other := n / g
			if g > other {
				g, other = other, g
			}
			return new(big.Int).SetUint64(g), new(big.Int).SetUint64(other), nil
		}
	}
}

func mulMont64(a, b, n, nInv uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	m := lo * nInv
	mHi, _ := bits.Mul64(m, n)
	if hi < mHi {
		return hi - mHi + n
	}
	return hi - mHi
}

func addMod64(a, b, n uint64) uint64 {
	if a >= n-b {
		return a - (n - b)
	}
	return a + b
}

func gcd64(a, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
