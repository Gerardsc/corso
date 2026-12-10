package kopia

import (
	"fmt"
	"sync"
	"testing"

	"github.com/alcionai/clues"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/Gerardsc/corso/src/internal/data"
	exchMock "github.com/Gerardsc/corso/src/internal/m365/service/exchange/mock"
	"github.com/Gerardsc/corso/src/internal/model"
	"github.com/Gerardsc/corso/src/internal/tester"
	"github.com/Gerardsc/corso/src/pkg/backup"
	"github.com/Gerardsc/corso/src/pkg/backup/identity"
	"github.com/Gerardsc/corso/src/pkg/count"
	"github.com/Gerardsc/corso/src/pkg/fault"
	"github.com/Gerardsc/corso/src/pkg/path"
)

type ConcurrentBackupsUnitSuite struct {
	tester.Suite
}

func TestConcurrentBackupsUnitSuite(t *testing.T) {
	suite.Run(t, &ConcurrentBackupsUnitSuite{Suite: tester.NewUnitSuite(t)})
}

// TestConcurrentBackupsOfDifferentOwners backs up several mailboxes to one
// repository at the same time, through one Wrapper and one ModelStore, the
// way `corso backup create exchange --parallel-mailboxes N` does.  Every
// backup must succeed, produce its own snapshot with its own source and its
// own item count, and every backup model written alongside must be stored.
// Run with -race to also check the wrapper for data races.
func (suite *ConcurrentBackupsUnitSuite) TestConcurrentBackupsOfDifferentOwners() {
	t := suite.T()

	ctx, flush := tester.NewContext(t)
	defer flush()

	c, err := openLocalKopiaRepo(t, ctx)
	require.NoError(t, err, clues.ToCore(err))

	w := &Wrapper{c}
	defer w.Close(ctx)

	// A ModelStore on the same conn, as a repository has.
	ms, err := NewModelStore(c)
	require.NoError(t, err, clues.ToCore(err))

	defer ms.Close(ctx)

	const (
		tenant = "a-tenant"
		owners = 6
	)

	type result struct {
		user  string
		items int
		stats *BackupStats
		err   error
	}

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		results = make([]result, owners)
	)

	for i := 0; i < owners; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			user := fmt.Sprintf("user-%d", i)
			items := 5 + i*3
			results[i] = result{user: user, items: items}

			reason := identity.NewReason(tenant, user, path.ExchangeService, path.EmailCategory)

			colPath, err := path.Build(tenant, user, path.ExchangeService, path.EmailCategory, false, "Inbox")
			if err != nil {
				results[i].err = err
				return
			}

			cols := []data.BackupCollection{exchMock.NewCollection(colPath, colPath, items)}

			<-start

			stats, _, _, err := w.ConsumeBackupCollections(
				ctx,
				[]identity.Reasoner{reason},
				nil,
				cols,
				nil,
				nil,
				true,
				count.New(),
				fault.New(true))
			if err != nil {
				results[i].err = err
				return
			}

			results[i].stats = stats

			results[i].err = ms.Put(ctx, model.BackupSchema, &backup.Backup{
				SnapshotID: stats.SnapshotID,
			})
		}(i)
	}

	close(start)
	wg.Wait()

	snapshots := map[string]bool{}

	for _, r := range results {
		require.NoError(t, r.err, "%s: %v", r.user, clues.ToCore(r.err))
		require.NotNil(t, r.stats, r.user)

		assert.Equal(t, r.items, r.stats.TotalFileCount, "%s: items in its snapshot", r.user)
		assert.False(t, r.stats.Incomplete, r.user)
		assert.Zero(t, r.stats.ErrorCount, r.user)

		snap, err := snapshot.LoadSnapshot(ctx, w.c, manifest.ID(r.stats.SnapshotID))
		require.NoError(t, err, "%s: snapshot loads: %v", r.user, clues.ToCore(err))

		assert.Equal(t, tenant+"-"+r.user, snap.Source.UserName, "%s: snapshot source", r.user)
		assert.False(t, snapshots[r.stats.SnapshotID], "%s: snapshot is its own", r.user)

		snapshots[r.stats.SnapshotID] = true
	}

	models, err := ms.GetIDsForType(ctx, model.BackupSchema, nil)
	require.NoError(t, err, clues.ToCore(err))
	assert.Len(t, models, owners, "every backup model stored")
}
