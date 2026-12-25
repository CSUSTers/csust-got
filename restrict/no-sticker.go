package restrict

import (
	"csust-got/orm"
	"csust-got/util"

	. "gopkg.in/telebot.v3"
)

// NoSticker is a switch for NoStickerMode.
func NoSticker(m *Message) {
	orm.ToggleNoStickerMode(m.Chat.ID)
	text := "NoStickerMode is off."
	if orm.IsNoStickerMode(m.Chat.ID) {
		text = "Do NOT send Sticker!"
	}
	util.SendMessage(m.Chat, text)
}
