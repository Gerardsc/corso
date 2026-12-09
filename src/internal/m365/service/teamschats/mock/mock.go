package stub

import (
	"github.com/Gerardsc/corso/src/pkg/backup/details"
)

func ItemInfo() details.ItemInfo {
	return details.ItemInfo{
		TeamsChats: &details.TeamsChatsInfo{
			ItemType: details.TeamsChat,
			Chat:     details.ChatInfo{},
		},
	}
}
