package desktop

import (
	"errors"
	"math"
	"sync"

	"github.com/klauspost/reedsolomon"
)

// Forward error correction for real-time video (see realtime.go).
//
// A frame is cut into k data shards of equal size (the last one padded),
// and the data shards into groups of at most rtGroupData. Each group gets
// the same number of Reed-Solomon parity shards, computed over GF(2^8):
// any rtGroupData of a group's shards, data or parity, rebuild its data.
// So a group survives as many lost shards as it has parity shards, and a
// frame survives when every group does.
//
// Why Reed-Solomon and not XOR parity: one XOR shard per group repairs a
// single loss, and two losses in a group are common on the links this is
// for. At 5 % random loss and the same 25 % overhead, a 16-shard frame in
// four groups of four data shards with one XOR shard each is lost 8.7 %
// of the time; in one group with four Reed-Solomon shards, 0.26 %. Bursts
// (Wi-Fi) make XOR worse still. The
// code comes from github.com/klauspost/reedsolomon (MIT; used by MinIO,
// kcp-go and others; SIMD on amd64 and arm64, plain Go elsewhere), which
// adds about 370 KB to the binary.
//
// Groups are sent interleaved (shard 0 of every group, then shard 1, ...),
// so that a burst of consecutive losses falls on different groups.

const (
	// rtGroupData is the most data shards in one FEC group: larger groups
	// need less parity for the same protection, but must arrive whole.
	rtGroupData = 32
	// rtMaxParity bounds the parity shards of one group.
	rtMaxParity = 32
	// rtMinFEC is the least parity, as a share of the data shards, on a
	// clean link; rtMaxFEC the most on a lossy one (a one-shard frame
	// gets one parity shard: 100 %). More than half would cost more than
	// it saves: on a lossy path QUIC's congestion control limits the
	// rate, and parity takes it from the video.
	rtMinFEC = 0.10
	rtMaxFEC = 0.50
	// rtTail is the chance of losing a group that the parity aims at:
	// rtTailDelta for delta frames, rtTailKey for key frames, whose loss
	// costs more (another key frame, a round trip later).
	rtTailDelta = 1e-3
	rtTailKey   = 1e-4
)

// shardLayout says how a frame is cut into shards.
type shardLayout struct {
	size   int // bytes per shard
	data   int // data shards (k)
	groups int // FEC groups
	parity int // parity shards per group
}

// total is the number of shards, data and parity.
func (l shardLayout) total() int { return l.data + l.groups*l.parity }

// valid checks a layout read from the wire against the bounds a receiver
// accepts (see rtMaxFrame and friends in realtime.go).
func (l shardLayout) valid() bool {
	if l.size < 1 || l.size > rtMaxShard || l.data < 1 || l.groups < 1 || l.groups > l.data ||
		l.parity < 0 || l.parity > rtMaxParity {
		return false
	}
	per := (l.data + l.groups - 1) / l.groups
	// A frame cut in several shards has shards of at least half the
	// smallest size a sender cuts to, and no group more parity than data:
	// that bounds the shards of a frame to twice rtMaxFrame/(rtMinShard/2).
	if l.data > 1 && l.size < rtMinShard/2 || l.parity > per {
		return false
	}
	return per <= rtGroupData && per+l.parity <= 256 && int64(l.data)*int64(l.size) <= rtMaxFrame+rtMaxShard
}

// group is the range of data shards [lo, hi) of group g: the groups
// differ in size by one at most, the larger ones first.
func (l shardLayout) group(g int) (lo, hi int) {
	base, extra := l.data/l.groups, l.data%l.groups
	lo = g*base + min(g, extra)
	hi = lo + base
	if g < extra {
		hi++
	}
	return lo, hi
}

// groupOf returns the group of shard i and its position among that
// group's shards (its data shards first, then its parity shards).
func (l shardLayout) groupOf(i int) (g, pos int) {
	if i < l.data {
		base, extra := l.data/l.groups, l.data%l.groups
		if big := extra * (base + 1); i < big {
			return i / (base + 1), i % (base + 1)
		} else {
			j := i - big
			return extra + j/base, j % base
		}
	}
	j := i - l.data
	g = j / l.parity
	lo, hi := l.group(g)
	return g, hi - lo + j%l.parity
}

// layoutFor cuts n bytes into shards of at most maxSize bytes, with
// parity(dataShardsInGroup) parity shards per group (the largest group
// decides).
func layoutFor(n, maxSize int, parity func(int) int) shardLayout {
	k := max(1, (n+maxSize-1)/maxSize)
	groups := (k + rtGroupData - 1) / rtGroupData
	per := (k + groups - 1) / groups
	return shardLayout{size: (n + k - 1) / k, data: k, groups: groups, parity: parity(per)}
}

// parityFor is how many parity shards a group of n data shards needs so
// that it is lost with a chance of at most tail when each shard is lost
// with chance p, within [rtMinFEC, rtMaxFEC] of n (and at least one).
func parityFor(n int, p, tail float64) int {
	lo := max(1, int(math.Ceil(float64(n)*rtMinFEC)))
	hi := min(rtMaxParity, max(1, int(math.Ceil(float64(n)*rtMaxFEC))))
	for m := lo; m < hi; m++ {
		if binomialTail(n+m, m, p) <= tail {
			return m
		}
	}
	return hi
}

// binomialTail is the chance that more than m of n independent trials
// fail, each with chance p.
func binomialTail(n, m int, p float64) float64 {
	if p <= 0 {
		return 0
	}
	if p >= 1 {
		return 1
	}
	// Sum the terms up to m and take the complement; the terms are built
	// one from the last to stay accurate for the small n here.
	term := math.Pow(1-p, float64(n)) // P(X = 0)
	sum := term
	for i := 1; i <= m; i++ {
		term *= float64(n-i+1) / float64(i) * p / (1 - p)
		sum += term
	}
	return max(0, 1-sum)
}

// rsCodecs caches the Reed-Solomon codecs by shape (data, parity): making
// one inverts a matrix.
var rsCodecs sync.Map // [2]int -> reedsolomon.Encoder

func rsCodec(data, parity int) (reedsolomon.Encoder, error) {
	key := [2]int{data, parity}
	if e, ok := rsCodecs.Load(key); ok {
		return e.(reedsolomon.Encoder), nil
	}
	e, err := reedsolomon.New(data, parity)
	if err != nil {
		return nil, err
	}
	actual, _ := rsCodecs.LoadOrStore(key, e)
	return actual.(reedsolomon.Encoder), nil
}

// encodeShards cuts payload into the shards of layout l and adds the
// parity. It returns the shards by index (data first, then the parity of
// group 0, group 1, ...); the data shards share one padded copy of
// payload.
func encodeShards(payload []byte, l shardLayout) ([][]byte, error) {
	buf := make([]byte, l.data*l.size)
	copy(buf, payload)
	shards := make([][]byte, l.total())
	for i := range l.data {
		shards[i] = buf[i*l.size : (i+1)*l.size : (i+1)*l.size]
	}
	if l.parity == 0 {
		return shards, nil
	}
	par := make([]byte, l.groups*l.parity*l.size)
	for g := range l.groups {
		lo, hi := l.group(g)
		enc, err := rsCodec(hi-lo, l.parity)
		if err != nil {
			return nil, err
		}
		group := make([][]byte, 0, hi-lo+l.parity)
		group = append(group, shards[lo:hi]...)
		for r := range l.parity {
			i := l.data + g*l.parity + r
			off := (g*l.parity + r) * l.size
			shards[i] = par[off : off+l.size : off+l.size]
			group = append(group, shards[i])
		}
		if err := enc.Encode(group); err != nil {
			return nil, err
		}
	}
	return shards, nil
}

// sendOrder is the order in which the shards of l go out: interleaved
// across groups, data before parity within each group.
func sendOrder(l shardLayout) []int {
	order := make([]int, 0, l.total())
	per := (l.data+l.groups-1)/l.groups + l.parity
	for pos := range per {
		for g := range l.groups {
			lo, hi := l.group(g)
			n := hi - lo
			switch {
			case pos < n:
				order = append(order, lo+pos)
			case pos-n < l.parity:
				order = append(order, l.data+g*l.parity+pos-n)
			}
		}
	}
	return order
}

var errUnrecoverable = errors.New("desktop: not enough shards to rebuild the group")

// rebuildGroup restores the missing data shards of group g from what
// arrived: data holds the frame's data shards (nil where missing, the
// others of size l.size), parity the group's parity shards likewise. The
// missing data shards are written to the slices in fill.
func rebuildGroup(l shardLayout, g int, data [][]byte, parity [][]byte) error {
	lo, hi := l.group(g)
	enc, err := rsCodec(hi-lo, l.parity)
	if err != nil {
		return err
	}
	shards := make([][]byte, 0, hi-lo+l.parity)
	shards = append(shards, data[lo:hi]...)
	shards = append(shards, parity...)
	if err := enc.ReconstructData(shards); err != nil {
		return errUnrecoverable
	}
	copy(data[lo:hi], shards[:hi-lo])
	return nil
}
