package handler

import (
	"context"
	_ "embed"
	"regexp"

	"github.com/mymmrac/telego"
)

// cheriCheriLady вшита в бинарь: голосовое должно уходить и в контейнере, где
// рядом с ботом нет исходников.
//
//go:embed cheri_cheri_lady.m4a
var cheriCheriLady []byte

const voiceFileName = "cheri_cheri_lady.m4a"

// mercedesRe ловит «мерседес» во всех падежах и числах (мерседеса, мерседесов,
// мерседесом…) и английское mercedes. Основа покрывает все окончания, поэтому
// регулярка не перечисляет их.
var mercedesRe = regexp.MustCompile(`(?i)мерседес|mercedes`)

// mentionsMercedes сообщает, есть ли в тексте упоминание Mercedes.
func mentionsMercedes(text string) bool {
	return mercedesRe.MatchString(text)
}

// sendVoice отвечает на сообщение голосовым с Cheri Cheri Lady.
func (h *Handler) sendVoice(ctx context.Context, chatID int64, messageID int) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	err := h.sendWithRetry(ctx, func() error {
		_, err := h.bot.SendVoice(ctx, &telego.SendVoiceParams{
			ChatID:          telego.ChatID{ID: chatID},
			Voice:           (&uploadFile{name: voiceFileName, data: cheriCheriLady}).inputFile(),
			ReplyParameters: &telego.ReplyParameters{MessageID: messageID},
		})
		return err
	})
	if err != nil {
		h.log.Error("send voice failed", "chat_id", chatID, "error", h.redact(err))
		return
	}
	h.log.Info("voice sent", "chat_id", chatID, "message_id", messageID)
}
