package fetch

import "testing"

func TestRankPassagesDeterministicScores(t *testing.T) {
	md := "# Guide\n\nalpha beta gamma delta epsilon zeta eta theta iota kappa. lambda mu alpha beta.\n\nbeta gamma delta alpha epsilon zeta."
	ps := segmentPassages(md)
	query := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu"
	first := rankPassages(ps, query)
	if len(first) == 0 {
		t.Fatal("no matches")
	}
	for range 50 {
		got := rankPassages(ps, query)
		if len(got) != len(first) {
			t.Fatalf("result count changed: %d vs %d", len(got), len(first))
		}
		for i := range got {
			if got[i] != first[i] {
				t.Fatalf("scores must be bit-identical across runs: %+v vs %+v", got[i], first[i])
			}
		}
	}
}
