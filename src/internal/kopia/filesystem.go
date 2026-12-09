package kopia

import (
	"context"

	"github.com/Gerardsc/corso/src/pkg/control/repository"
	"github.com/Gerardsc/corso/src/pkg/storage"
	"github.com/alcionai/clues"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
)

func filesystemStorage(
	ctx context.Context,
	repoOpts repository.Options,
	s storage.Storage,
) (blob.Storage, error) {
	fsCfg, err := s.ToFilesystemConfig()
	if err != nil {
		return nil, clues.StackWC(ctx, err)
	}

	opts := filesystem.Options{
		Path: fsCfg.Path,
	}

	store, err := filesystem.New(ctx, &opts, true)
	if err != nil {
		return nil, clues.StackWC(ctx, err)
	}

	return store, nil
}
