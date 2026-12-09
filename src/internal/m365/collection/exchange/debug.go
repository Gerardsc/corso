package exchange

import (
	"context"

	"github.com/Gerardsc/corso/src/internal/data"
	"github.com/Gerardsc/corso/src/pkg/store"
	"github.com/alcionai/clues"
)

func DeserializeMetadataFiles(
	ctx context.Context,
	colls []data.RestoreCollection,
) ([]store.MetadataFile, error) {
	return nil, clues.New("TODO: needs implementation")
}
