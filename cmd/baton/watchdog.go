package main

import (
	"errors"
	"strings"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/notify"
	"baton/internal/satellite"
)

// Credential names of the Mac watchdog's own Telegram bot. It is deliberately not the
// server's "telegram-token": the Mac never gets the server's bot, so a stolen laptop does
// not hand out the channel the server's alerts use, and the two keep working apart.
const (
	watchdogTokenCredential = "watchdog-telegram-token"
	serverTokenCredential   = "telegram-token"
)

// watchdogAlerts are the channels of the satellite watchdog: always the macOS notification;
// Telegram only when this Mac has its own bot token (credential watchdog-telegram-token)
// and satellite.watchdog_telegram_chat. The token is read from the store when an alert is
// sent (storing it needs no restart); the chat comes from the config loaded at start (editing it
// needs a restart of serve). With neither, the notification is all there is.
func watchdogAlerts(cfg config.Config, creds credentials.Store) []satellite.Alert {
	return []satellite.Alert{notify.Send, watchdogTelegram(cfg, creds, "")}
}

// watchdogTelegram is the Telegram channel; baseURL "" is the Bot API (tests point it at a fake).
func watchdogTelegram(cfg config.Config, creds credentials.Store, baseURL string) satellite.Alert {
	return func(title, body string) error {
		chat := strings.TrimSpace(cfg.Satellite.WatchdogTelegramChat)
		if chat == "" {
			return nil
		}
		tok, err := creds.Get(watchdogTokenCredential)
		if errors.Is(err, credentials.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		tok = strings.TrimSpace(tok)
		if server, err := creds.Get(serverTokenCredential); err == nil && strings.TrimSpace(server) == tok {
			return errors.New("credential " + watchdogTokenCredential + " is the server's bot token; make a separate bot for the Mac (BotFather)")
		}
		return notify.Telegram{Token: tok, Chat: chat, BaseURL: baseURL}.Send(title, body)
	}
}
