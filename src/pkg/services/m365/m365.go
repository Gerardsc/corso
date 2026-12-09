package m365

import (
	"context"

	"github.com/Gerardsc/corso/src/pkg/account"
	"github.com/Gerardsc/corso/src/pkg/control"
	"github.com/Gerardsc/corso/src/pkg/count"
	"github.com/Gerardsc/corso/src/pkg/fault"
	"github.com/Gerardsc/corso/src/pkg/services/m365/api"
	"github.com/Gerardsc/corso/src/pkg/services/m365/api/graph"
	"github.com/alcionai/clues"
)

type client struct {
	AC api.Client
}

func NewM365Client(
	ctx context.Context,
	acct account.Account,
	opts ...graph.Option,
) (client, error) {
	ac, err := makeAC(ctx, acct, opts...)
	return client{ac}, clues.Stack(err).OrNil()
}

// ---------------------------------------------------------------------------
// interfaces & structs
// ---------------------------------------------------------------------------

type getAller[T any] interface {
	GetAll(ctx context.Context, errs *fault.Bus) ([]T, error)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func makeAC(
	ctx context.Context,
	acct account.Account,
	opts ...graph.Option,
) (api.Client, error) {
	creds, err := acct.M365Config()
	if err != nil {
		return api.Client{}, clues.WrapWC(ctx, err, "getting m365 account creds")
	}

	cli, err := api.NewClient(
		creds,
		control.DefaultOptions(),
		count.New(),
		opts...)
	if err != nil {
		return api.Client{}, clues.WrapWC(ctx, err, "constructing api client")
	}

	// run a test to ensure credentials work for the client
	if err := cli.Access().GetToken(ctx); err != nil {
		return api.Client{}, clues.Wrap(err, "checking client connection")
	}

	return cli, nil
}
