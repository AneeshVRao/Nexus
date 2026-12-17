package balance

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

func backends(t *testing.T, n int) []*backend.Backend {
	t.Helper()
	var bs []*backend.Backend
	for i := 0; i < n; i++ {
		b, err := backend.New(fmt.Sprintf("http://127.0.0.1:%d", 9001+i), http.DefaultTransport)
		if err != nil {
			t.Fatal(err)
		}
		bs = append(bs, b)
	}
	return bs
}

func all(*backend.Backend) bool { return true }

func TestNewRejectsUnknownAlgorithm(t *testing.T) {
	if _, err := New("random-guess", backends(t, 2), Options{}); err == nil {
		t.Fatal("want an error for an unknown algorithm")
	}
}

func TestEveryPickerSkipsIneligible(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			bs := backends(t, 3)
			p, err := New(name, bs, Options{})
			if err != nil {
				t.Fatal(err)
			}
			notB := func(b *backend.Backend) bool { return b != bs[1] }
			for i := 0; i < 300; i++ {
				got := p.Pick(bs, notB)
				if got == nil || got == bs[1] {
					t.Fatalf("pick %d = %v, want a or c", i, got)
				}
				p.Done(got, time.Millisecond, false)
			}
			if got := p.Pick(bs, func(*backend.Backend) bool { return false }); got != nil {
				t.Fatalf("all ineligible: got %v, want nil", got.URL)
			}
			if got := p.Pick(nil, all); got != nil {
				t.Fatalf("empty pool: got %v, want nil", got.URL)
			}
		})
	}
}

func TestRoundRobinIsEven(t *testing.T) {
	bs := backends(t, 3)
	p, _ := New("round-robin", bs, Options{})
	counts := map[*backend.Backend]int{}
	for i := 0; i < 300; i++ {
		counts[p.Pick(bs, all)]++
	}
	for _, b := range bs {
		if counts[b] != 100 {
			t.Fatalf("counts = %v, want 100 each", counts)
		}
	}
}
