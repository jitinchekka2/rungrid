package simclock

import (
	"reflect"
	"testing"
)

func TestOrdering(t *testing.T) {
	tests := []struct {
		name  string
		sched []struct {
			at Time
			id int
		}
		want []int
	}{
		{"by time", []struct {
			at Time
			id int
		}{{30, 3}, {10, 1}, {20, 2}}, []int{1, 2, 3}},
		{"ties keep insertion order", []struct {
			at Time
			id int
		}{{5, 1}, {5, 2}, {5, 3}}, []int{1, 2, 3}},
		{"past clamps to now", []struct {
			at Time
			id int
		}{{0, 1}, {0, 2}}, []int{1, 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(1)
			var got []int
			for _, s := range tc.sched {
				s := s
				c.At(s.at, func() { got = append(got, s.id) })
			}
			c.RunUntil(100)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestStreamsAreIndependentAndStable(t *testing.T) {
	a := NewStream(7, "load").Uint64()
	b := NewStream(7, "load").Uint64()
	c := NewStream(7, "faults").Uint64()
	d := NewStream(8, "load").Uint64()
	if a != b {
		t.Fatal("same seed+name must repeat")
	}
	if a == c || a == d {
		t.Fatal("different name or seed must differ")
	}
}
