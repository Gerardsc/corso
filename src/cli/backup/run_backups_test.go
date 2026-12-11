package backup

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/Gerardsc/corso/src/cli/flags"
	"github.com/Gerardsc/corso/src/internal/common/idname"
	"github.com/Gerardsc/corso/src/internal/tester"
	"github.com/Gerardsc/corso/src/pkg/errs/core"
	"github.com/Gerardsc/corso/src/pkg/selectors"
)

type RunBackupsUnitSuite struct {
	tester.Suite
}

func TestRunBackupsUnitSuite(t *testing.T) {
	suite.Run(t, &RunBackupsUnitSuite{Suite: tester.NewUnitSuite(t)})
}

// fakeRunner is a backup of one owner that takes a little time and can fail.
type fakeRunner struct {
	owner string
	sched *fakeScheduler
}

func (f *fakeRunner) Run(ctx context.Context) error {
	n := f.sched.running.Add(1)
	defer f.sched.running.Add(-1)

	for {
		p := f.sched.peak.Load()
		if n <= p || f.sched.peak.CompareAndSwap(p, n) {
			break
		}
	}

	time.Sleep(20 * time.Millisecond)

	switch f.owner {
	case "fails":
		return assert.AnError
	case "disabled":
		return core.ErrServiceNotEnabled
	case "panics":
		panic("boom")
	}

	return nil
}

func (f *fakeRunner) OwnerID() string   { return "id-" + f.owner }
func (f *fakeRunner) OwnerName() string { return f.owner }
func (f *fakeRunner) BackupID() string  { return "backup-" + f.owner }

// fakeScheduler records which constructor built each backup and how many
// backups ran at the same time.
type fakeScheduler struct {
	running, peak atomic.Int32

	mu         sync.Mutex
	sequential []string
	parallel   []string
	printed    []string
}

func (fs *fakeScheduler) newFunc(record *[]string) newBackupFunc {
	return func(ctx context.Context, sel selectors.Selector, ins idname.Cacher) (backupRunner, error) {
		fs.mu.Lock()
		*record = append(*record, sel.DiscreteOwner)
		fs.mu.Unlock()

		if sel.DiscreteOwner == "cannot-start" {
			return nil, assert.AnError
		}

		return &fakeRunner{owner: sel.DiscreteOwner, sched: fs}, nil
	}
}

func (fs *fakeScheduler) run(
	ctx context.Context,
	owners []string,
	parallel int,
) []backupResult {
	sels := make([]selectors.Selector, 0, len(owners))
	for _, o := range owners {
		sels = append(sels, selectors.NewExchangeBackup([]string{o}).Selector)
	}

	return runBackups(
		ctx,
		"Exchange",
		sels,
		nil,
		parallel,
		fs.newFunc(&fs.sequential),
		fs.newFunc(&fs.parallel),
		func(_ context.Context, bid string) {
			fs.mu.Lock()
			fs.printed = append(fs.printed, bid)
			fs.mu.Unlock()
		})
}

func owners(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("mailbox-%02d", i)
	}

	return out
}

// TestSequential_Unchanged: with parallel 1 (the default) every backup is
// built with the repository's shared provider, one after the other.
func (suite *RunBackupsUnitSuite) TestSequential_Unchanged() {
	t := suite.T()

	ctx, flush := tester.NewContext(t)
	defer flush()

	fs := &fakeScheduler{}
	res := fs.run(ctx, owners(5), 1)

	require.Len(t, res, 5)
	assert.Equal(t, int32(1), fs.peak.Load(), "one backup at a time")
	assert.Len(t, fs.sequential, 5, "shared provider used")
	assert.Empty(t, fs.parallel, "no own providers built")
	assert.Equal(t, owners(5), fs.sequential, "selector order kept")
}

// TestParallel_BoundedAndComplete: with parallel N, at most N backups run at
// once, every owner is backed up exactly once with a provider of its own, and
// results come back in selector order.
func (suite *RunBackupsUnitSuite) TestParallel_BoundedAndComplete() {
	for _, parallel := range []int{2, 3, 8} {
		suite.Run(fmt.Sprintf("parallel %d", parallel), func() {
			t := suite.T()

			ctx, flush := tester.NewContext(t)
			defer flush()

			all := owners(11)
			fs := &fakeScheduler{}
			res := fs.run(ctx, all, parallel)

			require.Len(t, res, len(all))
			assert.LessOrEqual(t, fs.peak.Load(), int32(parallel), "never more than parallel at once")
			assert.Greater(t, fs.peak.Load(), int32(1), "actually ran in parallel")
			assert.Empty(t, fs.sequential, "shared provider never used")
			assert.ElementsMatch(t, all, fs.parallel, "each owner built once")

			for i, o := range all {
				assert.NoError(t, res[i].err, o)
				assert.Equal(t, "backup-"+o, res[i].backupID, "result %d in selector order", i)
			}

			assert.Len(t, fs.printed, len(all), "stats printed for every backup")
		})
	}
}

// TestParallel_FailuresStayPerOwner: one owner failing to start, failing to
// run, not having the service, or panicking does not stop or change the others.
func (suite *RunBackupsUnitSuite) TestParallel_FailuresStayPerOwner() {
	for _, parallel := range []int{1, 3} {
		suite.Run(fmt.Sprintf("parallel %d", parallel), func() {
			t := suite.T()

			ctx, flush := tester.NewContext(t)
			defer flush()

			all := []string{"ok-1", "cannot-start", "fails", "disabled", "ok-2"}
			if parallel > 1 {
				// a panic in a worker goroutine would otherwise end the process;
				// the sequential path keeps upstream's behaviour.
				all = append(all, "panics")
			}

			fs := &fakeScheduler{}
			res := fs.run(ctx, all, parallel)

			require.Len(t, res, len(all))

			byOwner := map[string]backupResult{}
			for i, o := range all {
				byOwner[o] = res[i]
			}

			assert.Equal(t, "backup-ok-1", byOwner["ok-1"].backupID)
			assert.Equal(t, "backup-ok-2", byOwner["ok-2"].backupID)
			assert.Error(t, byOwner["cannot-start"].err)
			assert.Error(t, byOwner["fails"].err)
			assert.True(t, byOwner["disabled"].skipped)
			assert.NoError(t, byOwner["disabled"].err)

			if parallel > 1 {
				assert.ErrorContains(t, byOwner["panics"].err, "panicked")
			}
		})
	}
}

func (suite *RunBackupsUnitSuite) TestValidateParallelMailboxes() {
	t := suite.T()

	for _, ok := range []int{1, 2, 8} {
		assert.NoError(t, validateParallelMailboxes(ok), ok)
	}

	for _, bad := range []int{0, -1, 9, 100} {
		assert.Error(t, validateParallelMailboxes(bad), bad)
	}
}

func (suite *RunBackupsUnitSuite) TestValidateParallelUsers() {
	t := suite.T()

	for _, ok := range []int{1, 3, 8} {
		assert.NoError(t, validateParallel(flags.ParallelUsersFN, ok), ok)
	}

	for _, bad := range []int{0, 9} {
		err := validateParallel(flags.ParallelUsersFN, bad)
		assert.ErrorContains(t, err, "--parallel-users", bad)
	}
}
