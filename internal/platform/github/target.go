package github

import (
	"context"
	"errors"
	"net/http"

	"github.com/xiefenga/batonic/internal/platform"
)

// VerifyTarget proves that the live tip extends the last verified target and
// that GitHub's recorded PR base lies on the baseline-to-tip history.
func (s *TokenSource) VerifyTarget(ctx context.Context, repo, baseline, previous, recorded, tip string) error {
	if _, err := repoName(repo); err != nil || !reviewOID(baseline) || !reviewOID(previous) || !reviewOID(recorded) || !reviewOID(tip) {
		return ErrReviewUncertain
	}
	if previous != tip {
		if err := s.fastForward(ctx, repo, previous, tip); err != nil {
			return err
		}
	}
	// A previously verified tip already has a chain back to the baseline.
	if recorded == baseline || recorded == previous || recorded == tip {
		return nil
	}
	if err := s.fastForward(ctx, repo, baseline, recorded); err != nil {
		return err
	}
	return s.fastForward(ctx, repo, recorded, tip)
}

func (s *TokenSource) fastForward(ctx context.Context, repo, from, to string) error {
	var comparison struct {
		Status    string
		Base      struct{ SHA string } `json:"base_commit"`
		MergeBase struct{ SHA string } `json:"merge_base_commit"`
		Ahead     *int                 `json:"ahead_by"`
		Behind    *int                 `json:"behind_by"`
	}
	path := "/repos/" + repo + "/compare/" + from + "..." + to + "?per_page=1"
	if err := s.read(ctx, http.MethodGet, path, nil, &comparison, nil); err != nil {
		return err
	}
	if comparison.Base.SHA == from && (comparison.Status == "behind" || comparison.Status == "diverged") {
		return errors.Join(ErrReviewUncertain, platform.ErrTargetChanged)
	}
	if comparison.Status != "ahead" || comparison.Base.SHA != from || comparison.MergeBase.SHA != from ||
		comparison.Ahead == nil || *comparison.Ahead <= 0 || comparison.Behind == nil || *comparison.Behind != 0 {
		return ErrReviewUncertain
	}
	return nil
}

// VerifyFetchAdvance verifies a strict fast-forward before initial coding.
func (s *TokenSource) VerifyFetchAdvance(ctx context.Context, repo, from, to string) error {
	if from == to {
		return ErrReviewUncertain
	}
	return s.VerifyTarget(ctx, repo, from, from, from, to)
}
