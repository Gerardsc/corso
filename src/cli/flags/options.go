package flags

import (
	"strconv"

	"github.com/spf13/cobra"
)

const (
	AlertsFN                      = "alerts"
	ConfigFileFN                  = "config-file"
	DeltaPageSizeFN               = "delta-page-size"
	DisableDeltaFN                = "disable-delta"
	DisableIncrementalsFN         = "disable-incrementals"
	DisableLazyItemReaderFN       = "disable-lazy-item-reader"
	DisableSlidingWindowLimiterFN = "disable-sliding-window-limiter"
	ForceItemDataDownloadFN       = "force-item-data-download"
	EnableImmutableIDFN           = "enable-immutable-id"
	FailFastFN                    = "fail-fast"
	FailedItemsFN                 = "failed-items"
	FetchParallelismFN            = "fetch-parallelism"
	ParallelMailboxesFN           = "parallel-mailboxes"
	ParallelUsersFN               = "parallel-users"
	NoPermissionsFN               = "no-permissions"
	RecoveredErrorsFN             = "recovered-errors"
	RunModeFN                     = "run-mode"
	SkippedItemsFN                = "skipped-items"
	SkipReduceFN                  = "skip-reduce"
)

var (
	ConfigFileFV                  string
	DeltaPageSizeFV               int
	DisableDeltaFV                bool
	DisableIncrementalsFV         bool
	DisableLazyItemReaderFV       bool
	DisableSlidingWindowLimiterFV bool
	ForceItemDataDownloadFV       bool
	EnableImmutableIDFV           bool
	FailFastFV                    bool
	FailedItemsFV                 string
	FetchParallelismFV            int
	ParallelMailboxesFV           int
	ParallelUsersFV               int
	ListAlertsFV                  string
	ListSkippedItemsFV            string
	ListRecoveredErrorsFV         string
	NoPermissionsFV               bool
	// RunMode describes the type of run, such as:
	// flagtest, dry, run.  Should default to 'run'.
	RunModeFV    string
	SkipReduceFV bool
)

// well-known flag values
const (
	RunModeFlagTest = "flag-test"
	RunModeRun      = "run"
)

// AddFailFastFlag adds a flag to toggle fail-fast error handling behavior.
func AddFailFastFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(&FailFastFV, FailFastFN, false, "stop processing immediately if any error occurs")
	// TODO: reveal this flag when fail-fast support is implemented
	cobra.CheckErr(fs.MarkHidden(FailFastFN))
}

// AddNoPermissionsFlag adds OneDrive flag for skipping restoring permissions
func AddNoPermissionsFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(&NoPermissionsFV, NoPermissionsFN, false, "don't restore file and folder permissions")
}

// AddSkipReduceFlag adds a hidden flag that allows callers to skip the selector
// reduction step.  Currently only intended for details commands, not restore.
func AddSkipReduceFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(&SkipReduceFV, SkipReduceFN, false, "Skip the selector reduce filtering")
	cobra.CheckErr(fs.MarkHidden(SkipReduceFN))
}

// AddDeltaPageSizeFlag adds a hidden flag that allows callers to reduce delta
// query page sizes below 500.
func AddDeltaPageSizeFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.IntVar(
		&DeltaPageSizeFV,
		DeltaPageSizeFN,
		500,
		"Control quantity of items returned in paged queries. Valid range is [1-500]. Default: 500")
	cobra.CheckErr(fs.MarkHidden(DeltaPageSizeFN))
}

// MaxParallelMailboxes bounds --parallel-mailboxes.  Exchange throttles per
// mailbox, so more mailboxes at once do not make any one mailbox busier; the
// bound is about memory and the app-wide Graph limits, not about Exchange.
const MaxParallelMailboxes = 8

// AddParallelMailboxesFlag adds --parallel-mailboxes: how many mailboxes an
// Exchange backup processes at the same time.  Default 1, one after the other.
func AddParallelMailboxesFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.IntVar(
		&ParallelMailboxesFV,
		ParallelMailboxesFN,
		1,
		"Number of mailboxes to back up at the same time. Exchange Online limits "+
			"concurrent requests per mailbox, so this speeds up backups of several "+
			"mailboxes without increasing the load on any one of them. Each mailbox "+
			"in flight uses its own memory. Valid range is [1-8]. Default: 1")
}

// AddFetchParallelismFlag adds a hidden flag that allows callers to reduce call
// paralellism (ie, the corso worker pool size) from 4 to as low as 1.
func AddFetchParallelismFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.IntVar(
		&FetchParallelismFV,
		FetchParallelismFN,
		4,
		"Control the number of concurrent data fetches for Exchange. Valid range is [1-4]. Default: 4")
	cobra.CheckErr(fs.MarkHidden(FetchParallelismFN))
}

// Adds the hidden '--disable-incrementals' cli flag which, when set, disables
// incremental backups.
func AddDisableIncrementalsFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&DisableIncrementalsFV,
		DisableIncrementalsFN,
		false,
		"Disable incremental data retrieval in backups.")
	cobra.CheckErr(fs.MarkHidden(DisableIncrementalsFN))
}

// Adds the hidden '--force-item-data-download' cli flag which, when set,
// disables kopia-assisted incremental backups.
func AddForceItemDataDownloadFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&ForceItemDataDownloadFV,
		ForceItemDataDownloadFN,
		false,
		"Disable cached data checks in backups to force item redownloads for "+
			"items changed since the last successful backup.")
	cobra.CheckErr(fs.MarkHidden(ForceItemDataDownloadFN))
}

// Adds the hidden '--disable-delta' cli flag which, when set, disables
// delta based backups.
func AddDisableDeltaFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&DisableDeltaFV,
		DisableDeltaFN,
		false,
		"Disable delta based data retrieval in backups.")
	cobra.CheckErr(fs.MarkHidden(DisableDeltaFN))
}

// Adds the hidden '--enable-immutable-id' cli flag which, when set, enables
// immutable IDs for Exchange
func AddEnableImmutableIDFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&EnableImmutableIDFV,
		EnableImmutableIDFN,
		false,
		"Enable exchange immutable ID.")
	cobra.CheckErr(fs.MarkHidden(EnableImmutableIDFN))
}

// AddRunModeFlag adds the hidden --run-mode flag.
func AddRunModeFlag(cmd *cobra.Command, persistent bool) {
	fs := cmd.Flags()
	if persistent {
		fs = cmd.PersistentFlags()
	}

	fs.StringVar(&RunModeFV, RunModeFN, "run", "What mode to run: dry, test, run.  Defaults to run.")
	cobra.CheckErr(fs.MarkHidden(RunModeFN))
}

// AddDisableSlidingWindowLimiterFN disables the experimental sliding window rate
// limiter for graph API requests. This is only relevant for exchange backups.
// Exchange restores continue to use the default token bucket rate limiter.
// Setting this flag switches exchange backups to use the default token bucket
// rate limiter.
func AddDisableSlidingWindowLimiterFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&DisableSlidingWindowLimiterFV,
		DisableSlidingWindowLimiterFN,
		false,
		"Disable sliding window rate limiter.")
	cobra.CheckErr(fs.MarkHidden(DisableSlidingWindowLimiterFN))
}

// AddDisableLazyItemReader disables lazy item reader, such that we fall back to
// prefetch reader. This flag is currently only meant for groups conversations
// backup. Although it can be utilized for other services in future.
//
// This flag should only be used if lazy item reader is the default choice and
// we want to fallback to prefetch reader.
func AddDisableLazyItemReader(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(
		&DisableLazyItemReaderFV,
		DisableLazyItemReaderFN,
		false,
		"Disable lazy item reader.")
	cobra.CheckErr(fs.MarkHidden(DisableLazyItemReaderFN))
}

// AddParallelUsersFlag adds --parallel-users: how many users' OneDrives a
// OneDrive backup processes at the same time.  Default 1, one after the
// other.  Every user is still saved as a backup of its own, so a user that
// finishes is kept even if another one fails or the run is stopped.
func AddParallelUsersFlag(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.IntVar(
		&ParallelUsersFV,
		ParallelUsersFN,
		1,
		"Number of users whose OneDrive is backed up at the same time. Each "+
			"user is saved as its own backup as soon as it is done. "+
			"Between 1 and "+strconv.Itoa(MaxParallelMailboxes)+".")
}
