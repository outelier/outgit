package hooks

import (
	"context"
	"fmt"
)

type Companion string

const CompanionPostCommit Companion = "post-commit"

func (s Store) InstallCompanion(ctx context.Context, companion Companion, binary string) (Status, error) {
	if companion != CompanionPostCommit {
		return Status{}, fmt.Errorf("unsupported companion %q", companion)
	}
	statuses, err := s.install(ctx, []string{string(companion)}, binary, true)
	if err != nil {
		return Status{}, err
	}
	return statuses[0], nil
}

func (s Store) UninstallCompanion(ctx context.Context, companion Companion) (Status, error) {
	if companion != CompanionPostCommit {
		return Status{}, fmt.Errorf("unsupported companion %q", companion)
	}
	statuses, err := s.uninstall(ctx, []string{string(companion)}, true)
	if err != nil {
		return Status{}, err
	}
	return statuses[0], nil
}

func (s Store) CompanionStatus(ctx context.Context, companion Companion) (Status, error) {
	if companion != CompanionPostCommit {
		return Status{}, fmt.Errorf("unsupported companion %q", companion)
	}
	state, entries, err := s.openHooks(ctx, []string{string(companion)}, true)
	if err != nil {
		return Status{}, err
	}
	defer state.close()
	return entries[0].status, nil
}
