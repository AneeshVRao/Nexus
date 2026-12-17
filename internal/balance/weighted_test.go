package balance

import (
	"strings"
	"testing"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

func weighted(t *testing.T, weights ...int) ([]*backend.Backend, Picker) {
	t.Helper()
	bs := backends(t, len(weights))
	for i, w := range weights {
		bs[i].Weight = w
	}
	p, err := New("weighted-round-robin", bs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return bs, p
}

func TestWeightedRoundRobinIsSmooth(t *testing.T) {
	bs, p := weighted(t, 5, 1, 1)
	name := map[*backend.Backend]string{bs[0]: "a", bs[1]: "b", bs[2]: "c"}
	var seq []string
	for i := 0; i < 7; i++ {
		seq = append(seq, name[p.Pick(bs, all)])
	}
	if got := strings.Join(seq, " "); got != "a a b a c a a" {
		t.Fatalf("sequence = %q, want the smooth NGINX order %q", got, "a a b a c a a")
	}
	counts := map[*backend.Backend]int{}
	for i := 0; i < 7000; i++ {
		counts[p.Pick(bs, all)]++
	}
	if counts[bs[0]] != 5000 || counts[bs[1]] != 1000 || counts[bs[2]] != 1000 {
		t.Fatalf("counts = %d/%d/%d, want 5000/1000/1000", counts[bs[0]], counts[bs[1]], counts[bs[2]])
	}
}

func TestWeightedRoundRobinSharesOutAnIneligibleBackend(t *testing.T) {
	bs, p := weighted(t, 5, 1, 1)
	notA := func(b *backend.Backend) bool { return b != bs[0] }
	counts := map[*backend.Backend]int{}
	for i := 0; i < 1000; i++ {
		counts[p.Pick(bs, notA)]++
	}
	if counts[bs[0]] != 0 || counts[bs[1]] != 500 || counts[bs[2]] != 500 {
		t.Fatalf("counts = %d/%d/%d, want 0/500/500", counts[bs[0]], counts[bs[1]], counts[bs[2]])
	}
}
