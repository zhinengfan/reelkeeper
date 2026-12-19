package selector

import (
	"errors"
	"math"
	"testing"
)

func TestBlankAttributeIsMissing(t *testing.T) {
	r := DefaultRulesFor(KindPan)
	condition := AttrRule{Field: "attrs.source", NotIn: []string{"excluded"}}
	r.Filters.Attrs = []AttrRule{condition}
	q := Query{Title: "Show"}
	c := []Candidate{{Title: q.Title, Attrs: map[string]string{"source": " "}}}
	if rows, err := Rank(c, q, r); !errors.Is(err, ErrAllFiltered) {
		t.Errorf("blank source passed requirement: rows=%v err=%v", rows, err)
	}
	r.Filters.Attrs = nil
	condition.Score = 30
	r.Scoring.Attrs = []AttrRule{condition}
	if d, err := Pick(c, q, r); err != nil || d.Score != r.Scoring.TitleExact {
		t.Errorf("blank source earned bonus: decision=%v err=%v", d, err)
	}
}

func TestNumericRuleRequiresFiniteValues(t *testing.T) {
	r := DefaultRules()
	r.Filters.Attrs = []AttrRule{{Field: "priority", Gte: floatPtr(1)}}
	for _, value := range []string{"NaN", "+Inf"} {
		_, err := Pick([]Candidate{{Title: "Show", Attrs: map[string]string{"priority": value}}}, Query{Title: "Show"}, r)
		if !errors.Is(err, ErrAllFiltered) {
			t.Errorf("value %s: got %v, want ErrAllFiltered", value, err)
		}
	}
	for _, bound := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		r.Filters.Attrs[0].Gte = floatPtr(bound)
		if err := r.Validate(); err == nil {
			t.Errorf("validated non-finite bound %v", bound)
		}
	}
}

func TestOverrideEveryBound(t *testing.T) {
	r := DefaultRules()
	r.Filters.Attrs = []AttrRule{
		{Field: "rating", Gte: floatPtr(5), Lte: floatPtr(8)},
		{Field: "attrs.rating", Gte: floatPtr(6), Max: floatPtr(7)},
	}
	r.SetAttrMin("rating", 3, "")
	r.SetAttrMax("rating", 10, "")
	for _, value := range []string{"3", "10"} {
		_, err := Pick([]Candidate{{Title: "Show", Attrs: map[string]string{"rating": value}}}, Query{Title: "Show"}, r)
		if err != nil {
			t.Errorf("overridden rating %s: %v", value, err)
		}
	}
}
