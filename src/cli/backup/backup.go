package backup

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/Gerardsc/corso/src/cli/flags"
	. "github.com/Gerardsc/corso/src/cli/print"
	"github.com/Gerardsc/corso/src/cli/utils"
	"github.com/Gerardsc/corso/src/internal/common/color"
	"github.com/Gerardsc/corso/src/internal/common/idname"
	"github.com/Gerardsc/corso/src/internal/data"
	"github.com/Gerardsc/corso/src/internal/observe"
	"github.com/Gerardsc/corso/src/internal/operations"
	"github.com/Gerardsc/corso/src/pkg/backup"
	"github.com/Gerardsc/corso/src/pkg/backup/details"
	"github.com/Gerardsc/corso/src/pkg/control"
	"github.com/Gerardsc/corso/src/pkg/errs/core"
	"github.com/Gerardsc/corso/src/pkg/logger"
	"github.com/Gerardsc/corso/src/pkg/path"
	"github.com/Gerardsc/corso/src/pkg/repository"
	"github.com/Gerardsc/corso/src/pkg/selectors"
	"github.com/Gerardsc/corso/src/pkg/store"
	"github.com/alcionai/clues"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
)

var ErrEmptyBackup = clues.New("no items in backup")

// ---------------------------------------------------------------------------
// adding commands to cobra
// ---------------------------------------------------------------------------

var subCommandFuncs = []func() *cobra.Command{
	createCmd,
	listCmd,
	detailsCmd,
	deleteCmd,
}

var serviceCommands = []func(cmd *cobra.Command) *cobra.Command{
	addExchangeCommands,
	addOneDriveCommands,
	addSharePointCommands,
	addGroupsCommands,
	addTeamsChatsCommands,
}

// AddCommands attaches all `corso backup * *` commands to the parent.
func AddCommands(cmd *cobra.Command) {
	backupC := backupCmd()
	cmd.AddCommand(backupC)

	for _, sc := range subCommandFuncs {
		subCommand := sc()
		backupC.AddCommand(subCommand)

		for _, addBackupTo := range serviceCommands {
			sc := addBackupTo(subCommand)
			flags.AddAllProviderFlags(sc)
			flags.AddAllStorageFlags(sc)
		}
	}
}

// ---------------------------------------------------------------------------
// commands
// ---------------------------------------------------------------------------

// The backup category of commands.
// `corso backup [<subcommand>] [<flag>...]`
func backupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "backup",
		Short: "Backup your service data",
		Long:  `Backup the data stored in one of your M365 services.`,
		RunE:  handleBackupCmd,
		Args:  cobra.NoArgs,
	}
}

// Handler for flat calls to `corso backup`.
// Produces the same output as `corso backup --help`.
func handleBackupCmd(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// The backup create subcommand.
// `corso backup create <service> [<flag>...]`
var createCommand = "create"

func createCmd() *cobra.Command {
	return &cobra.Command{
		Use:   createCommand,
		Short: "Backup an M365 Service",
		RunE:  handleCreateCmd,
		Args:  cobra.NoArgs,
	}
}

// Handler for calls to `corso backup create`.
// Produces the same output as `corso backup create --help`.
func handleCreateCmd(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// The backup list subcommand.
// `corso backup list <service> [<flag>...]`
var listCommand = "list"

func listCmd() *cobra.Command {
	return &cobra.Command{
		Use:   listCommand,
		Short: "List the history of backups",
		RunE:  handleListCmd,
		Args:  cobra.NoArgs,
	}
}

// Handler for calls to `corso backup list`.
// Produces the same output as `corso backup list --help`.
func handleListCmd(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// The backup details subcommand.
// `corso backup details <service> [<flag>...]`
var detailsCommand = "details"

func detailsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   detailsCommand,
		Short: "Shows the details of a backup",
		RunE:  handleDetailsCmd,
		Args:  cobra.NoArgs,
	}
}

// Handler for calls to `corso backup details`.
// Produces the same output as `corso backup details --help`.
func handleDetailsCmd(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// The backup delete subcommand.
// `corso backup delete <service> [<flag>...]`
var deleteCommand = "delete"

func deleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   deleteCommand,
		Short: "Deletes a backup",
		RunE:  handleDeleteCmd,
		Args:  cobra.NoArgs,
	}
}

// Handler for calls to `corso backup delete`.
// Produces the same output as `corso backup delete --help`.
func handleDeleteCmd(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// ---------------------------------------------------------------------------
// common handlers
// ---------------------------------------------------------------------------

// standard set of selector behavior that we want used in the cli
var defaultSelectorConfig = selectors.Config{OnlyMatchItemNames: true}

func genericCreateCommand(
	ctx context.Context,
	r repository.Repositoryer,
	serviceName string,
	selectorSet []selectors.Selector,
	ins idname.Cacher,
	parallel int,
) error {
	results := runBackups(
		ctx,
		serviceName,
		selectorSet,
		ins,
		parallel,
		runnerFrom(r.NewBackupWithLookup),
		runnerFrom(r.NewBackupWithOwnProvider),
		func(ictx context.Context, bid string) { printBackupStats(ictx, r, bid) })

	var (
		bIDs []string
		errs = []error{}
	)

	// Results are reported in selector order, whatever order the backups
	// finished in, so the output does not depend on scheduling.
	for _, res := range results {
		switch {
		case res.skipped:
		case res.err != nil:
			errs = append(errs, res.err)
		default:
			bIDs = append(bIDs, res.backupID)
		}
	}

	bups, berrs := r.Backups(ctx, bIDs)
	if berrs.Failure() != nil {
		return Only(ctx, clues.Wrap(berrs.Failure(), "Unable to retrieve backup results from storage"))
	}

	if len(bups) > 0 {
		Info(ctx, "\nCompleted Backups:")
		backup.PrintAll(ctx, bups)
	}

	if len(errs) > 0 {
		sb := fmt.Sprintf("%d of %d backups failed:\n", len(errs), len(selectorSet))

		for i, e := range errs {
			logger.CtxErr(ctx, e).Errorf("Backup %d of %d failed", i+1, len(selectorSet))
			sb += "∙ " + e.Error() + "\n"
		}

		return Only(ctx, clues.New(sb))
	}

	return nil
}

// backupResult is the outcome of one resource owner's backup.
type backupResult struct {
	backupID string
	err      error
	// skipped is set when the service is not enabled for the owner: not a
	// failure, and no backup.
	skipped bool
}

// runBackups backs up every selector in selectorSet and returns one result
// per selector, in the same order.
//
// With parallel <= 1 the owners are processed one after the other on the
// repository's own data provider, exactly as before.  With parallel > 1, up
// to that many owners are processed at the same time, each with a data
// provider (and so Graph clients and throttling state) of its own: Exchange
// Online limits concurrent requests per app per mailbox, so each mailbox in
// flight gets its own allowance, and the per-run state a provider keeps is
// never shared between two runs.  The kopia repository is shared; it supports
// concurrent write sessions, and the owners' snapshots never overlap.
func runBackups(
	ctx context.Context,
	serviceName string,
	selectorSet []selectors.Selector,
	ins idname.Cacher,
	parallel int,
	newSequential, newParallel newBackupFunc,
	printStats func(ctx context.Context, backupID string),
) []backupResult {
	results := make([]backupResult, len(selectorSet))

	if parallel <= 1 {
		for i, sel := range selectorSet {
			results[i] = runOneBackup(ctx, serviceName, sel, ins, newSequential, printStats)
		}

		return results
	}

	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, parallel)
	)

	for i, sel := range selectorSet {
		sem <- struct{}{}

		wg.Add(1)

		go func(i int, sel selectors.Selector) {
			defer wg.Done()
			defer func() { <-sem }()

			defer func() {
				if rec := recover(); rec != nil {
					results[i] = backupResult{
						err: clues.New(fmt.Sprintf("%s: backup panicked: %v", sel.DiscreteOwner, rec)),
					}
				}
			}()

			results[i] = runOneBackup(ctx, serviceName, sel, ins, newParallel, printStats)
		}(i, sel)
	}

	wg.Wait()

	return results
}

// backupRunner is the part of an operations.BackupOperation that
// runOneBackup uses; an interface so the scheduling can be tested without
// Microsoft 365.
type backupRunner interface {
	Run(ctx context.Context) error
	OwnerID() string
	OwnerName() string
	BackupID() string
}

type opRunner struct {
	op operations.BackupOperation
}

func (o *opRunner) Run(ctx context.Context) error { return o.op.Run(ctx) }
func (o *opRunner) OwnerID() string               { return o.op.ResourceOwner.ID() }
func (o *opRunner) OwnerName() string             { return o.op.ResourceOwner.Name() }
func (o *opRunner) BackupID() string              { return string(o.op.Results.BackupID) }

type newBackupFunc func(
	ctx context.Context,
	sel selectors.Selector,
	ins idname.Cacher,
) (backupRunner, error)

// runnerFrom adapts a repository constructor to a newBackupFunc.
func runnerFrom(
	f func(context.Context, selectors.Selector, idname.Cacher) (operations.BackupOperation, error),
) newBackupFunc {
	return func(ctx context.Context, sel selectors.Selector, ins idname.Cacher) (backupRunner, error) {
		op, err := f(ctx, sel, ins)
		if err != nil {
			return nil, err
		}

		return &opRunner{op: op}, nil
	}
}

// runOneBackup sets up and runs the backup of one resource owner.
func runOneBackup(
	ctx context.Context,
	serviceName string,
	discSel selectors.Selector,
	ins idname.Cacher,
	newBackup newBackupFunc,
	printStats func(ctx context.Context, backupID string),
) backupResult {
	discSel.Configure(defaultSelectorConfig)

	var (
		owner = discSel.DiscreteOwner
		ictx  = clues.Add(ctx, "resource_owner_selected", owner)
	)

	logger.Ctx(ictx).Infof("setting up backup")

	bo, err := newBackup(ictx, discSel, ins)
	if err != nil {
		Errf(
			ictx,
			"%s\nCause: %s",
			"Unable to initiate backup",
			err.Error())

		return backupResult{err: clues.WrapWC(ictx, err, owner)}
	}

	ictx = clues.Add(
		ictx,
		"resource_owner_id", bo.OwnerID(),
		"resource_owner_name", clues.Hide(bo.OwnerName()))

	logger.Ctx(ictx).Infof("running backup")

	err = bo.Run(ictx)
	if err != nil {
		if errors.Is(err, core.ErrServiceNotEnabled) {
			logger.Ctx(ictx).Infow("service not enabled",
				"resource_owner_id", bo.OwnerID(),
				"service", serviceName)

			return backupResult{skipped: true}
		}

		Errf(
			ictx,
			"%s\nCause: %s",
			"Unable to complete backup",
			err.Error())

		return backupResult{err: clues.Wrap(err, owner)}
	}

	if !DisplayJSONFormat() {
		Infof(ictx, "Backup complete %s %s", observe.Bullet, color.BlueOutput(bo.BackupID()))
		printStats(ictx, bo.BackupID())
	} else {
		Infof(ictx, "Backup complete - ID: %v\n", bo.BackupID())
	}

	return backupResult{backupID: bo.BackupID()}
}

// genericDeleteCommand is a helper function that all services can use
// for the removal of an entry from the repository
func genericDeleteCommand(
	cmd *cobra.Command,
	pst path.ServiceType,
	designation string,
	bID, args []string,
) error {
	if utils.HasNoFlagsAndShownHelp(cmd) {
		return nil
	}

	if flags.RunModeFV == flags.RunModeFlagTest {
		return nil
	}

	ctx := clues.Add(cmd.Context(), "delete_backup_id", bID)

	r, _, err := utils.GetAccountAndConnect(ctx, cmd, pst)
	if err != nil {
		return Only(ctx, err)
	}

	defer utils.CloseRepo(ctx, r)

	if err := r.DeleteBackups(ctx, true, bID...); err != nil {
		return Only(ctx, clues.Wrap(err, fmt.Sprintf("Deleting backup %v", bID)))
	}

	Infof(ctx, "Deleted %s backup %v", designation, bID)

	return nil
}

// genericListCommand is a helper function that all services can use
// to display the backup IDs saved within the repository
func genericListCommand(
	cmd *cobra.Command,
	bID string,
	service path.ServiceType,
	args []string,
) error {
	ctx := cmd.Context()

	if flags.RunModeFV == flags.RunModeFlagTest {
		return nil
	}

	r, _, err := utils.GetAccountAndConnect(ctx, cmd, service)
	if err != nil {
		return Only(ctx, err)
	}

	defer utils.CloseRepo(ctx, r)

	if len(bID) > 0 {
		fe, b, errs := r.GetBackupErrors(ctx, bID)
		if errs.Failure() != nil {
			if errors.Is(errs.Failure(), data.ErrNotFound) {
				return Only(ctx, clues.New("No backup exists with the id "+bID))
			}

			return Only(ctx, clues.Wrap(errs.Failure(), "Failed to list backup id "+bID))
		}

		b.Print(ctx)
		fe.PrintItems(
			ctx,
			!ifShow(flags.ListAlertsFV),
			!ifShow(flags.FailedItemsFV),
			!ifShow(flags.ListSkippedItemsFV),
			!ifShow(flags.ListRecoveredErrorsFV))

		return nil
	}

	bs, err := r.BackupsByTag(ctx, store.Service(service))
	if err != nil {
		return Only(ctx, clues.Wrap(err, "Failed to list backups in the repository"))
	}

	backup.PrintAll(ctx, bs)

	return nil
}

func genericDetailsCommand(
	cmd *cobra.Command,
	backupID string,
	sel selectors.Selector,
) (*details.Details, error) {
	ctx := cmd.Context()

	r, rdao, err := utils.GetAccountAndConnect(ctx, cmd, path.OneDriveService)
	if err != nil {
		return nil, clues.Stack(err)
	}

	defer utils.CloseRepo(ctx, r)

	return genericDetailsCore(
		ctx,
		r,
		backupID,
		sel,
		rdao.Opts)
}

func genericDetailsCore(
	ctx context.Context,
	bg repository.BackupGetter,
	backupID string,
	sel selectors.Selector,
	opts control.Options,
) (*details.Details, error) {
	ctx = clues.Add(ctx, "backup_id", backupID)

	sel.Configure(selectors.Config{OnlyMatchItemNames: true})

	d, _, errs := bg.GetBackupDetails(ctx, backupID)
	// TODO: log/track recoverable errors
	if errs.Failure() != nil {
		if errors.Is(errs.Failure(), data.ErrNotFound) {
			return nil, clues.New("no backup exists with the id " + backupID)
		}

		return nil, clues.Wrap(errs.Failure(), "Failed to get backup details in the repository")
	}

	if len(d.Entries) == 0 {
		return nil, ErrEmptyBackup
	}

	if opts.SkipReduce {
		return d, nil
	}

	d, err := sel.Reduce(ctx, d, errs)
	if err != nil {
		return nil, clues.Wrap(err, "filtering backup details to selection")
	}

	return d, nil
}

// ---------------------------------------------------------------------------
// helper funcs
// ---------------------------------------------------------------------------

func ifShow(flag string) bool {
	return strings.ToLower(strings.TrimSpace(flag)) == "show"
}

func printBackupStats(ctx context.Context, r repository.Repositoryer, bid string) {
	b, err := r.Backup(ctx, bid)
	if err != nil {
		logger.CtxErr(ctx, err).Error("finding backup immediately after backup operation completion")
		return
	}

	b.ToPrintable().Stats.PrintProperties(ctx)
}
