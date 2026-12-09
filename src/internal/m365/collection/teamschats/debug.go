package teamschats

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
	return nil, clues.New("no metadata stored for this service/category")
}
