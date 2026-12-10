package eval

import "hash/fnv"

// Split names which side of the train/held-out divide a query falls on.
type Split string

const (
	SplitTrain   Split = "train"
	SplitHeldOut Split = "heldout"
)

// heldOutModulus: one query in five is held out (20%). The assignment is a
// pure function of the query text, so it is stable across runs, set
// reorderings and additions: a query never migrates between splits and
// tuning on "train" can never leak into "heldout".
const heldOutModulus = 5

// SplitOf deterministically assigns a query to a split by hashing its text.
func SplitOf(query string) Split {
	h := fnv.New32a()
	_, _ = h.Write([]byte(query))
	if h.Sum32()%heldOutModulus == 0 {
		return SplitHeldOut
	}
	return SplitTrain
}

// Partition splits the set into its train and held-out halves, preserving order.
func (s Set) Partition() (train, held Set) {
	for _, c := range s.Queries {
		if SplitOf(c.Query) == SplitHeldOut {
			held.Queries = append(held.Queries, c)
		} else {
			train.Queries = append(train.Queries, c)
		}
	}
	return train, held
}

// SplitStat is hit-rate/MRR within one split.
type SplitStat struct {
	Queries int     `json:"queries"`
	HitRate float64 `json:"hit_rate"`
	MRR     float64 `json:"mrr"`
}
