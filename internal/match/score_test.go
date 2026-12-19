package match

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

func signal(year int) tmdb.Result {
	return tmdb.Result{
		ID:           65432,
		Name:         "信号",
		OriginalName: "시그널",
		Year:         year,
		Origin:       []string{"KR"},
		Popularity:   12.5,
	}
}

// TestMatchExactNameAndYearAutoAccepts (positive half).
func TestMatchExactNameAndYearAutoAccepts(t *testing.T) {
	best, confident := Match(context.Background(), "信号", 2016, []tmdb.Result{signal(2016)}, nil)
	if best == nil {
		t.Fatal("Match returned no candidate")
	}
	if !confident {
		t.Fatalf("exact name+year not confident: score=%v", best.Score)
	}
	if best.Score != 1.0 {
		t.Errorf("score = %v, want 1.0", best.Score)
	}
	if best.Result.ID != 65432 {
		t.Errorf("id = %d, want 65432", best.Result.ID)
	}
	if best.Reason != "name_exact+year_exact+keyword_hit" {
		t.Errorf("reason = %q", best.Reason)
	}
}

// TestMatchSameNameDifferentYearQueues (negative half).
func TestMatchSameNameDifferentYearQueues(t *testing.T) {
	best, confident := Match(context.Background(), "信号", 2016, []tmdb.Result{signal(2015)}, nil)
	if best == nil {
		t.Fatal("Match returned no candidate")
	}
	if confident {
		t.Fatalf("same name but wrong year was accepted: score=%v", best.Score)
	}
	if best.Score >= 0.85 {
		t.Errorf("score = %v, want < 0.85", best.Score)
	}
}

func TestMatchNormalizesQuery(t *testing.T) {
	best, confident := Match(context.Background(), "愛的迫降 (2019)", 2019, []tmdb.Result{{
		ID: 94796, Name: "爱的迫降", OriginalName: "사랑의 불시착", Year: 2019, Origin: []string{"KR"},
	}}, nil)
	if best == nil || !confident {
		t.Fatalf("normalized query not accepted: best=%+v confident=%v", best, confident)
	}
}

func TestMatchOriginSignal(t *testing.T) {
	candidate := signal(2016)
	candidate.Origin = []string{"CN"}
	withoutOrigin, _ := Match(context.Background(), "信号", 2016, []tmdb.Result{candidate}, nil)
	withWrongOrigin, _ := MatchWithOrigin(context.Background(), "信号", 2016, "KR", []tmdb.Result{candidate}, nil)
	if withoutOrigin.Score != 1.0 {
		t.Fatalf("score without origin = %v, want 1.0", withoutOrigin.Score)
	}
	if withWrongOrigin.Score >= 0.85 {
		t.Errorf("wrong origin score = %v, want below threshold", withWrongOrigin.Score)
	}
}

func TestScoreAllSorted(t *testing.T) {
	candidates := []tmdb.Result{
		{ID: 2, Name: "无关", Year: 2016, Popularity: 100},
		signal(2016),
	}
	scored, auto := ScoreAll(context.Background(), "信号", 2016, "", candidates, nil)
	if auto != 0.85 {
		t.Errorf("auto accept = %v, want 0.85", auto)
	}
	if len(scored) != 2 || scored[0].Result.ID != 65432 {
		t.Fatalf("scored order = %+v, want 65432 first", scored)
	}
}

func TestMatchEmptyCandidates(t *testing.T) {
	best, confident := Match(context.Background(), "信号", 2016, nil, nil)
	if best != nil || confident {
		t.Errorf("empty candidates returned best=%+v confident=%v", best, confident)
	}
}
