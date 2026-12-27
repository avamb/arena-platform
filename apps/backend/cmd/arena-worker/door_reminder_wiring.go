package main

import (
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerDoorReminderHandler registers scanner.door_reminder (spec 75,
// section 5): the personal reminder of an owner or manager about the
// controllers of the next dates. arena-bot polls the token of the
// event-center bot, this process only sends with it. The job always
// registers; without EVENTS_TELEGRAM_BOT_TOKEN it does nothing.
func registerDoorReminderHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	var sender doorreminder.Sender
	bundle, err := i18n.NewBundle()
	switch {
	case err != nil:
		logger.Error("door reminders are off: message catalogs not loaded", "error", err.Error())
	case cfg.EventsTelegramBotToken != "":
		sender = salesnotify.NewTelegramSender(cfg.EventsTelegramBotToken, "")
	}
	reg.Register(doorreminder.JobType, doorreminder.New(doorreminder.Options{
		Pool: pool, Sender: sender, Bundle: bundle, Logger: logger,
	}).Handler())
	logger.Info("door reminders registered", "enabled", sender != nil)
}
