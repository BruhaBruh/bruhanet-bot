// Package reminder напоминает юзерам об окончании подписки (за неделю и за сутки).
// Доставку делает outbox-воркер, пакет только ставит сообщения в очередь.
package reminder

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/Jolymmiles/remnawave-api-go/v3/api"
	"github.com/go-telegram/bot/models"
	"github.com/redis/go-redis/v9"

	"github.com/bruhabruh/bruhanet/bot/internal/observability"
	"github.com/bruhabruh/bruhanet/core/model"
	"github.com/bruhabruh/bruhanet/pkg/remnawave"
	"github.com/bruhabruh/bruhanet/pkg/stlog"
)

type Kind string

const (
	Week Kind = "week"
	Day  Kind = "day"
)

// Thresholds — пороги напоминаний из настроек: за сколько до окончания слать Week и Day.
type Thresholds func(ctx context.Context) (week, day time.Duration)

type Enqueuer interface {
	Enqueue(ctx context.Context, m model.OutboxMessage) error
}

// Render строит текст (HTML) и клавиатуру напоминания юзеру id.
type Render func(ctx context.Context, id int64, kind Kind, expireAt time.Time, subURL string) (string, *models.InlineKeyboardMarkup)

type Users interface {
	Users(ctx context.Context) iter.Seq2[api.UserItemInfo, error]
}

type Reminder struct {
	users  Users
	q      Enqueuer
	render Render
	rdb    *redis.Client
	now    func() time.Time
	limits Thresholds
}

func New(users Users, q Enqueuer, render Render, rdb *redis.Client, limits Thresholds, now func() time.Time) *Reminder {
	if now == nil {
		now = time.Now
	}
	return &Reminder{users: users, q: q, render: render, rdb: rdb, now: now, limits: limits}
}

// Run — один проход по всем юзерам панели.
func (r *Reminder) Run(ctx context.Context) {
	now := r.now()
	weekWindow, dayWindow := r.limits(ctx)
	// ключ должен пережить окно: иначе при длинном пороге напоминание придёт снова
	dedupTTL := weekWindow + 24*time.Hour
	for u, err := range r.users.Users(ctx) {
		if err != nil {
			stlog.Error(ctx, "failed to list remnawave users", "error", err)
			return
		}
		id, ok := remnawave.TelegramID(u)
		if !ok {
			continue
		}
		left := u.ExpireAt.Sub(now)
		var kind Kind
		switch {
		case left <= 0:
			continue
		case left <= dayWindow:
			kind = Day
		case left <= weekWindow:
			kind = Week
		default:
			continue
		}
		r.remind(stlog.With(ctx, "telegram_id", id, "kind", string(kind)), u, id, kind, dedupTTL)
	}
}

func (r *Reminder) remind(ctx context.Context, u api.UserItemInfo, id int64, kind Kind, dedupTTL time.Duration) {
	key := fmt.Sprintf("notify:%d:%d:%s", id, u.ExpireAt.Unix(), kind)
	fresh, err := r.rdb.SetNX(ctx, key, 1, dedupTTL).Result()
	if err != nil {
		stlog.Error(ctx, "failed to set reminder key", "error", err)
		return
	}
	if !fresh {
		return
	}
	text, kb := r.render(ctx, id, kind, u.ExpireAt, u.SubscriptionUrl)
	err = r.q.Enqueue(ctx, model.OutboxMessage{
		EventType: "reminder", ChatID: id, Text: text, ParseMode: string(models.ParseModeHTML), Keyboard: kb,
	})
	if err != nil {
		if delErr := r.rdb.Del(context.WithoutCancel(ctx), key).Err(); delErr != nil {
			stlog.Error(ctx, "failed to delete reminder key", "error", delErr)
		}
		stlog.Warn(ctx, "failed to enqueue reminder, will retry", "error", err)
		return
	}
	observability.RemindersSent.WithLabelValues(string(kind)).Inc()
	stlog.Info(ctx, "reminder queued")
}

// Release снимает дедуп-ключи юзера: outbox не смог доставить напоминание (сбой сети, 5xx), и следующий проход Run
// поставит его заново. Безопасно удалять все ключи юзера: за проход действует одно окно (Day или Week), а ключи
// прошлых подписок уже не участвуют. Сбой Redis только логируется: напоминание в худшем случае не повторится.
func (r *Reminder) Release(ctx context.Context, id int64) {
	ctx = context.WithoutCancel(stlog.With(ctx, "telegram_id", id))
	var keys []string
	it := r.rdb.Scan(ctx, 0, fmt.Sprintf("notify:%d:*", id), 100).Iterator()
	for it.Next(ctx) {
		keys = append(keys, it.Val())
	}
	if err := it.Err(); err != nil {
		stlog.Error(ctx, "failed to scan reminder keys", "error", err)
		return
	}
	if len(keys) == 0 {
		return
	}
	n, err := r.rdb.Del(ctx, keys...).Result()
	if err != nil {
		stlog.Error(ctx, "failed to release reminder keys", "error", err)
		return
	}
	stlog.Info(ctx, "reminder released for retry", "keys", n)
}
