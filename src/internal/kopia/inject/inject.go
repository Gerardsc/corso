package inject

import (
	"context"

	"github.com/Gerardsc/corso/src/internal/common/prefixmatcher"
	"github.com/Gerardsc/corso/src/internal/data"
	"github.com/Gerardsc/corso/src/internal/kopia"
	"github.com/Gerardsc/corso/src/pkg/backup/details"
	"github.com/Gerardsc/corso/src/pkg/backup/identity"
	"github.com/Gerardsc/corso/src/pkg/count"
	"github.com/Gerardsc/corso/src/pkg/fault"
	"github.com/Gerardsc/corso/src/pkg/path"
)

type (
	BackupConsumer interface {
		ConsumeBackupCollections(
			ctx context.Context,
			backupReasons []identity.Reasoner,
			bases kopia.BackupBases,
			cs []data.BackupCollection,
			pmr prefixmatcher.StringSetReader,
			tags map[string]string,
			buildTreeWithBase bool,
			counter *count.Bus,
			errs *fault.Bus,
		) (*kopia.BackupStats, *details.Builder, kopia.DetailsMergeInfoer, error)
	}

	RestoreProducer interface {
		ProduceRestoreCollections(
			ctx context.Context,
			snapshotID string,
			paths []path.RestorePaths,
			bc kopia.ByteCounter,
			errs *fault.Bus,
		) ([]data.RestoreCollection, error)
	}

	BaseFinder interface {
		FindBases(
			ctx context.Context,
			reasons []identity.Reasoner,
			tags map[string]string,
		) kopia.BackupBases
	}
)
