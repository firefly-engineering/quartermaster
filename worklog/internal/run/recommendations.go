package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// readRecommendations collects and checks the recommendations of run's reviewer: nil and "" when
// there are none yet, else them or why their file failed a check. An error is a
// file that could not be had, for no fault of its own, or a run with nowhere for a reviewer.
func readRecommendations(ctx context.Context, run environment.Collected) (*publish.Recommendations, string, error) {
	data, err := run.File(ctx, environment.Recommendations, publish.MaxRecommendationsSize)
	switch {
	case errors.Is(err, environment.ErrNoReviewer):
		return nil, "", errors.New("no sandbox state directory to read recommendations from")
	case errors.Is(err, fs.ErrNotExist):
		return nil, "", nil
	case errors.Is(err, environment.Symlink):
		return nil, "are in a symlink", nil
	case errors.Is(err, environment.NotRegular):
		return nil, "are not in a regular file", nil
	case errors.Is(err, environment.TooLarge):
		return nil, fmt.Sprintf("are over %d bytes", publish.MaxRecommendationsSize), nil
	case err != nil:
		return nil, "", fmt.Errorf("the recommendations could not be read: %w", err)
	}
	r, err := publish.ParseRecommendations(data)
	if err != nil {
		return nil, err.Error(), nil
	}
	return &r, "", nil
}
