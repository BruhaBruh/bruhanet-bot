package outbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bruhabruh/bruhanet/bot/internal/content"
	"github.com/bruhabruh/bruhanet/bot/internal/observability"
	"github.com/bruhabruh/bruhanet/bot/internal/tgtest"
	"github.com/bruhabruh/bruhanet/core/broadcast"
	"github.com/bruhabruh/bruhanet/core/model"
	"github.com/bruhabruh/bruhanet/core/payflow"
	"github.com/bruhabruh/bruhanet/core/settings"
	"github.com/bruhabruh/bruhanet/core/store"
	"github.com/bruhabruh/bruhanet/pkg/stlog"
)

type fakeQueue struct {
	mu   sync.Mutex
	next int64
	rows []model.OutboxItem

	broadcasts map[uuid.UUID]*model.Broadcast // счётчики «в БД»
	direct     map[int64]string               // direct_id → статус
	blocked    []int64
	received   map[int64]int
	markErr    error

	photos      map[uuid.UUID]*fakePhoto
	setFileErr  error
	setFileCall int
}

type fakePhoto struct {
	content []byte
	fileID  string
}

func (q *fakeQueue) PhotoForSend(_ context.Context, id uuid.UUID) (string, []byte, string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := q.photos[id]
	if p == nil {
		return "", nil, "", store.ErrNotFound
	}
	if p.fileID != "" {
		return p.fileID, nil, "image/png", nil
	}
	return "", p.content, "image/png", nil
}

func (q *fakeQueue) SetPhotoFileID(_ context.Context, id uuid.UUID, fileID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.setFileCall++
	if q.setFileErr != nil {
		return q.setFileErr
	}
	if p := q.photos[id]; p != nil && p.fileID == "" {
		p.fileID = fileID
	}
	return nil
}

func (q *fakeQueue) addPhoto(content string) uuid.UUID {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.photos == nil {
		q.photos = map[uuid.UUID]*fakePhoto{}
	}
	id := uuid.New()
	q.photos[id] = &fakePhoto{content: []byte(content)}
	return id
}

func (q *fakeQueue) photo(id uuid.UUID) fakePhoto {
	q.mu.Lock()
	defer q.mu.Unlock()
	return *q.photos[id]
}

func (q *fakeQueue) MarkBotBlocked(_ context.Context, id int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.blocked = append(q.blocked, id)
	return q.markErr
}

func (q *fakeQueue) AddBroadcastReceived(_ context.Context, id int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.received == nil {
		q.received = map[int64]int{}
	}
	q.received[id]++
	return nil
}

func (q *fakeQueue) addBroadcast(total int) uuid.UUID {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.broadcasts == nil {
		q.broadcasts = map[uuid.UUID]*model.Broadcast{}
	}
	id := uuid.New()
	q.broadcasts[id] = &model.Broadcast{ID: id, Total: total}
	return id
}

func (q *fakeQueue) BroadcastDelivered(_ context.Context, id uuid.UUID, ok bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	b := q.broadcasts[id]
	if b == nil {
		return store.ErrNotFound
	}
	if ok {
		b.Sent++
	} else {
		b.Failed++
	}
	return nil
}

func (q *fakeQueue) FinishBroadcast(_ context.Context, id uuid.UUID) (model.Broadcast, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	b := q.broadcasts[id]
	if b == nil {
		return model.Broadcast{}, store.ErrNotFound
	}
	now := time.Now()
	b.FinishedAt = &now
	return *b, nil
}

func (q *fakeQueue) DirectDelivered(_ context.Context, id int64, ok bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.direct == nil {
		q.direct = map[int64]string{}
	}
	q.direct[id] = map[bool]string{true: model.DirectSent, false: model.DirectFailed}[ok]
	return nil
}

func (q *fakeQueue) broadcast(id uuid.UUID) model.Broadcast {
	q.mu.Lock()
	defer q.mu.Unlock()
	return *q.broadcasts[id]
}

func (q *fakeQueue) add(ms ...model.OutboxMessage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, m := range ms {
		q.next++
		q.rows = append(q.rows, model.OutboxItem{ID: q.next, OutboxMessage: m})
	}
}

func (q *fakeQueue) OutboxBatch(_ context.Context, limit int) ([]model.OutboxItem, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.rows[:min(limit, len(q.rows))]), nil
}

func (q *fakeQueue) DeleteOutbox(_ context.Context, id int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.rows = slices.DeleteFunc(q.rows, func(i model.OutboxItem) bool { return i.ID == id })
	return nil
}

func (q *fakeQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.rows)
}

// drain гоняет воркер, пока очередь не опустеет (или таймаут), и останавливает его.
func drain(t *testing.T, w *Worker, q *fakeQueue) {
	t.Helper()
	w.interval, w.idle = time.Millisecond, time.Millisecond
	w.backoff = func(int) time.Duration { return time.Millisecond }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for q.len() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if q.len() != 0 {
		t.Fatalf("queue not drained: %d left", q.len())
	}
}

func setup(t *testing.T) (*tgtest.Server, *fakeQueue, *Worker) {
	t.Helper()
	srv := tgtest.NewServer(t)
	q := &fakeQueue{}
	return srv, q, New(q, srv.Bot(t), nil, nil)
}

func count(event, result string) float64 {
	return testutil.ToFloat64(observability.OutboxMessages.WithLabelValues(event, result))
}

// Review Focus 5: строка, поставленная до перехода на HTML (MarkdownV2), уходит как есть.
func TestWorkerSendsAndDeletes(t *testing.T) {
	srv, q, w := setup(t)
	before := count("reminder", "sent")
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi", ParseMode: "MarkdownV2"})
	drain(t, w, q)
	calls := srv.Calls("sendMessage")
	if len(calls) != 1 || calls[0].Params.Get("chat_id") != "7" || calls[0].Params.Get("text") != "hi" ||
		calls[0].Params.Get("parse_mode") != "MarkdownV2" {
		t.Fatalf("calls: %+v", calls)
	}
	if count("reminder", "sent")-before != 1 {
		t.Fatal("sent metric not incremented")
	}
}

func TestWorkerCopy(t *testing.T) {
	srv, q, w := setup(t)
	q.add(model.OutboxMessage{EventType: "broadcast", ChatID: 7, FromChatID: 9, MessageID: 5})
	drain(t, w, q)
	calls := srv.Calls("copyMessage")
	if len(calls) != 1 || calls[0].Params.Get("from_chat_id") != "9" || calls[0].Params.Get("message_id") != "5" {
		t.Fatalf("calls: %+v", calls)
	}
	if len(srv.Calls("sendMessage")) != 0 {
		t.Fatal("unexpected sendMessage")
	}
}

func TestWorkerForbiddenDropped(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi"})
	drain(t, w, q)
	if n := len(srv.Calls("sendMessage")); n != 1 {
		t.Fatalf("attempts = %d", n)
	}
}

func TestTooManyRequestsParsed(t *testing.T) {
	if _, err := tgtestErr(t); err == nil {
		t.Fatal("want error")
	}
}

func TestWorker429(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChatRetryAfter(7, 1)
	dropped := count("reminder", "dropped")
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi"})
	go func() {
		time.Sleep(300 * time.Millisecond)
		srv.FailChat(7, 0, "")
	}()
	start := time.Now()
	drain(t, w, q)
	if time.Since(start) < time.Second {
		t.Fatalf("no retry_after pause: %v", time.Since(start))
	}
	if n := len(srv.Calls("sendMessage")); n != 2 {
		t.Fatalf("attempts = %d", n)
	}
	if count("reminder", "dropped") != dropped {
		t.Fatal("dropped grew")
	}
}

func TestWorkerGivesUp(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 500, "Internal")
	dropped := count("reminder", "dropped")
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi"})
	drain(t, w, q)
	if n := len(srv.Calls("sendMessage")); n != maxAttempts {
		t.Fatalf("attempts = %d", n)
	}
	if count("reminder", "dropped")-dropped != 1 {
		t.Fatal("dropped not incremented")
	}
}

// Итог рассылки собирается из счётчиков стора; 403 получателя — failed+1.
func TestWorkerBroadcastSummary(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(8, 403, "Forbidden: bot was blocked by the user")
	id := q.addBroadcast(2)
	sent, failed := testutil.ToFloat64(observability.BroadcastMessages.WithLabelValues("sent")),
		testutil.ToFloat64(observability.BroadcastMessages.WithLabelValues("failed"))
	q.add(
		model.OutboxMessage{EventType: "broadcast", ChatID: 7, Text: "hi", ParseMode: "HTML", Broadcast: id.String()},
		model.OutboxMessage{EventType: "broadcast", ChatID: 8, Text: "hi", ParseMode: "HTML", Broadcast: id.String()},
		model.OutboxMessage{EventType: "broadcast_summary", ChatID: 1, ParseMode: "HTML", Broadcast: id.String()},
	)
	drain(t, w, q)
	if b := q.broadcast(id); b.Sent != 1 || b.Failed != 1 || b.FinishedAt == nil {
		t.Fatalf("store counters: %+v", b)
	}
	calls := srv.Calls("sendMessage")
	last := calls[len(calls)-1]
	if len(calls) != 3 || last.Params.Get("chat_id") != "1" || last.Params.Get("parse_mode") != "HTML" ||
		last.Params.Get("text") != "Разослано: <b>1</b>, не доставлено: <b>1</b>" {
		t.Fatalf("calls: %+v", calls)
	}
	if testutil.ToFloat64(observability.BroadcastMessages.WithLabelValues("sent"))-sent != 1 ||
		testutil.ToFloat64(observability.BroadcastMessages.WithLabelValues("failed"))-failed != 1 {
		t.Fatal("broadcast metrics")
	}
}

// Review Focus 2: рестарт посреди рассылки — новый Worker, итог из стора полный.
func TestWorkerBroadcastSurvivesRestart(t *testing.T) {
	srv, q, w := setup(t)
	id := q.addBroadcast(3)
	for _, chat := range []int64{7, 8, 9} {
		q.add(model.OutboxMessage{EventType: "broadcast", ChatID: chat, Text: "hi", ParseMode: "HTML", Broadcast: id.String()})
	}
	q.add(model.OutboxMessage{EventType: "broadcast_summary", ChatID: 1, ParseMode: "HTML", Broadcast: id.String()})

	first, _ := q.OutboxBatch(t.Context(), 2)
	for _, it := range first { // до «рестарта» ушли двое
		if !w.process(t.Context(), it) {
			t.Fatal("process failed")
		}
	}
	w2 := New(q, srv.Bot(t), nil, nil)
	drain(t, w2, q)
	calls := srv.Calls("sendMessage")
	if got := calls[len(calls)-1].Params.Get("text"); got != "Разослано: <b>3</b>, не доставлено: <b>0</b>" {
		t.Fatalf("summary = %q", got)
	}
}

// Строки /a до этого деплоя: рассылки нет в таблице — ничего не считаем, итог-заглушка.
func TestWorkerLegacyBroadcast(t *testing.T) {
	for _, mode := range []string{"HTML", "MarkdownV2"} {
		t.Run(mode, func(t *testing.T) {
			srv, q, w := setup(t)
			legacy := uuid.NewString()
			q.add(
				model.OutboxMessage{EventType: "broadcast", ChatID: 7, FromChatID: 1, MessageID: 2, Broadcast: legacy},
				model.OutboxMessage{EventType: "broadcast", ChatID: 8, FromChatID: 1, MessageID: 2, Broadcast: "not-a-uuid"},
				model.OutboxMessage{EventType: "broadcast_summary", ChatID: 1, ParseMode: mode, Broadcast: legacy},
			)
			drain(t, w, q)
			if n := len(srv.Calls("copyMessage")); n != 2 {
				t.Fatalf("copies = %d", n)
			}
			calls := srv.Calls("sendMessage")
			if len(calls) != 1 || calls[0].Params.Get("text") != "Рассылка завершена" || calls[0].Params.Get("parse_mode") != mode {
				t.Fatalf("calls: %+v", calls)
			}
		})
	}
}

func TestWorkerPhoto(t *testing.T) {
	srv, q, w := setup(t)
	q.add(model.OutboxMessage{EventType: "direct", ChatID: 7, Text: "<b>hi</b>", ParseMode: "HTML", Photo: "file-1", DirectID: 3})
	drain(t, w, q)
	calls := srv.Calls("sendPhoto")
	if len(calls) != 1 || calls[0].Params.Get("chat_id") != "7" || calls[0].Params.Get("photo") != "file-1" ||
		calls[0].Params.Get("caption") != "<b>hi</b>" || calls[0].Params.Get("parse_mode") != "HTML" {
		t.Fatalf("calls: %+v", calls)
	}
	if len(srv.Calls("sendMessage")) != 0 {
		t.Fatal("unexpected sendMessage")
	}
	if q.direct[3] != model.DirectSent {
		t.Fatalf("direct = %v", q.direct)
	}
}

// Рассылка с кнопками и «без звука»: клавиатура и disable_notification уходят и в текст, и в фото; обычное сообщение — без них.
func TestWorkerBroadcastButtonsAndSilent(t *testing.T) {
	srv, q, w := setup(t)
	kb := broadcast.Keyboard([]broadcast.Button{{Text: "Сайт", URL: "https://e.com", Style: "primary"}, {Text: "Ещё", URL: "https://e.org"}})
	q.add(
		model.OutboxMessage{EventType: "broadcast", ChatID: 7, Text: "t", ParseMode: "HTML", Keyboard: kb, Silent: true},
		model.OutboxMessage{EventType: "broadcast", ChatID: 8, Text: "cap", ParseMode: "HTML", Photo: "f1", Keyboard: kb, Silent: true},
		model.OutboxMessage{EventType: "broadcast", ChatID: 9, Text: "plain", ParseMode: "HTML"},
	)
	drain(t, w, q)
	for _, c := range append(srv.Calls("sendMessage"), srv.Calls("sendPhoto")...) {
		chat := c.Params.Get("chat_id")
		markup := c.Params.Get("reply_markup")
		silent := c.Params.Get("disable_notification")
		if chat == "9" {
			if markup != "" || silent == "true" {
				t.Errorf("plain: markup=%q silent=%q", markup, silent)
			}
			continue
		}
		if silent != "true" || !strings.Contains(markup, `"url":"https://e.com"`) || !strings.Contains(markup, `"style":"primary"`) ||
			!strings.Contains(markup, `"text":"Ещё"`) {
			t.Errorf("chat %s: markup=%q silent=%q", chat, markup, silent)
		}
	}
	if len(srv.Calls("sendPhoto")) != 1 || len(srv.Calls("sendMessage")) != 2 {
		t.Fatalf("calls: msg=%d photo=%d", len(srv.Calls("sendMessage")), len(srv.Calls("sendPhoto")))
	}
}

// Review Focus 4: юзер заблокировал бота — личное сообщение помечено «не доставлено».
func TestWorkerDirectForbidden(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	q.add(
		model.OutboxMessage{EventType: "direct", ChatID: 7, Text: "hi", ParseMode: "HTML", DirectID: 1},
		model.OutboxMessage{EventType: "direct", ChatID: 7, Text: "hi", Photo: "f", ParseMode: "HTML", DirectID: 2},
	)
	drain(t, w, q)
	if q.direct[1] != model.DirectFailed || q.direct[2] != model.DirectFailed {
		t.Fatalf("direct = %v", q.direct)
	}
}

func tgtestErr(t *testing.T) (*bot.Bot, error) {
	t.Helper()
	srv := tgtest.NewServer(t)
	srv.FailChatRetryAfter(7, 3)
	b := srv.Bot(t)
	_, err := b.SendMessage(t.Context(), &bot.SendMessageParams{ChatID: 7, Text: "x"})
	var tm *bot.TooManyRequestsError
	if !errors.As(err, &tm) || tm.RetryAfter != 3 {
		t.Fatalf("err = %v", err)
	}
	return b, err
}

// ctxQueue — fakeQueue, у которого DeleteOutbox падает при отменённом ctx и при failDeletes > 0.
type ctxQueue struct {
	*fakeQueue
	failDeletes int
}

func (q *ctxQueue) DeleteOutbox(ctx context.Context, id int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.failDeletes > 0 {
		q.failDeletes--
		return errors.New("db down")
	}
	return q.fakeQueue.DeleteOutbox(ctx, id)
}

func TestWorker429ZeroRetryAfterDoesNotSpin(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChatRetryAfter(7, 0)
	it := model.OutboxItem{ID: 1, OutboxMessage: model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi"}}
	q.add(it.OutboxMessage)
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	w.process(ctx, it)
	if n := len(srv.Calls("sendMessage")); n != 1 {
		t.Fatalf("attempts = %d, want 1 (sleep >= 1s)", n)
	}
}

func TestWorkerDeleteSurvivesCanceledCtx(t *testing.T) {
	_, q, w := setup(t)
	cq := &ctxQueue{fakeQueue: q}
	w.q = cq
	it := model.OutboxItem{ID: 1, OutboxMessage: model.OutboxMessage{EventType: "reminder", ChatID: 7}}
	q.add(it.OutboxMessage)
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // отмена между отправкой и удалением
	if !w.remove(ctx, it, true) || q.len() != 0 {
		t.Fatalf("delete failed under canceled ctx, left=%d", q.len())
	}
}

func TestWorkerTallyAfterDelete(t *testing.T) {
	_, q, w := setup(t)
	cq := &ctxQueue{fakeQueue: q, failDeletes: 1}
	w.q = cq
	id := q.addBroadcast(1)
	it := model.OutboxItem{ID: 1, OutboxMessage: model.OutboxMessage{
		EventType: "broadcast", ChatID: 7, Text: "hi", Broadcast: id.String(),
	}}
	q.add(it.OutboxMessage)
	if w.process(t.Context(), it) {
		t.Fatal("process must report delete failure")
	}
	if b := q.broadcast(id); b.Sent != 0 {
		t.Fatalf("counted before delete: %+v", b)
	}
	if !w.process(t.Context(), it) {
		t.Fatal("second process must succeed")
	}
	if b := q.broadcast(id); b.Sent != 1 {
		t.Fatalf("broadcast = %+v, want sent=1", b)
	}
}

// Одна рассылка = +1 к bot_broadcasts_total при обработке итога, в том числе у строк /a.
func TestWorkerBroadcastsTotal(t *testing.T) {
	_, q, w := setup(t)
	before := testutil.ToFloat64(observability.Broadcasts)
	q.add(
		model.OutboxMessage{EventType: "broadcast_summary", ChatID: 1, ParseMode: "HTML", Broadcast: q.addBroadcast(0).String()},
		model.OutboxMessage{EventType: "broadcast_summary", ChatID: 1, ParseMode: "MarkdownV2", Broadcast: uuid.NewString()},
	)
	drain(t, w, q)
	if got := testutil.ToFloat64(observability.Broadcasts) - before; got != 2 {
		t.Fatalf("broadcasts_total delta = %v, want 2", got)
	}
}

func TestWorkerForbiddenMarksUserBlocked(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	srv.FailChat(8, 400, "Bad Request: chat not found")
	q.add(
		model.OutboxMessage{EventType: "payment_result", ChatID: 7, Text: "x"},
		model.OutboxMessage{EventType: "reminder", ChatID: 8, Text: "x"},
	)
	drain(t, w, q)
	if !slices.Equal(q.blocked, []int64{7}) {
		t.Fatalf("blocked = %v", q.blocked)
	}

	// Сбой записи флага не держит очередь.
	q.markErr = errors.New("db down")
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "x"})
	drain(t, w, q)
}

func TestWorkerCountsReceivedBroadcasts(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(8, 403, "Forbidden: bot was blocked by the user")
	id := q.addBroadcast(2).String()
	q.add(
		model.OutboxMessage{EventType: "broadcast", ChatID: 7, Text: "x", Broadcast: id},
		model.OutboxMessage{EventType: "broadcast", ChatID: 8, Text: "x", Broadcast: id},
		model.OutboxMessage{EventType: "broadcast", ChatID: 7, Text: "y", Broadcast: "legacy"},
		model.OutboxMessage{EventType: "direct", ChatID: 7, Text: "z", DirectID: 1},
		model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "z"},
	)
	drain(t, w, q)
	if q.received[7] != 2 || q.received[8] != 0 {
		t.Fatalf("received = %v", q.received)
	}
}

// Рассылка с переменными: на каждого получателя свои значения, значения экранированы, строка без флага — как есть.
func TestWorkerRendersTemplate(t *testing.T) {
	srv := tgtest.NewServer(t)
	q := &fakeQueue{}
	src := &tgtest.Source{}
	src.SetSettings(map[string][]byte{"vars": []byte(`{"my":"x<y"}`)})
	src.SetContact(7, model.UserContact{FirstName: "<Анна>"})
	src.SetContact(8, model.UserContact{FirstName: "Боб"})
	cnt := content.New(src, settings.Defaults(map[int]int{1: 1}, "+7", "Банк", "https://t.me/s"), time.Hour, nil)
	w := New(q, srv.Bot(t), cnt.Render, nil)

	const tpl = "Привет, <b>{{.name}}</b> {{.my}} {{.gone}}"
	q.add(model.OutboxMessage{EventType: "broadcast", ChatID: 7, Text: tpl, ParseMode: "HTML", Template: true})
	q.add(model.OutboxMessage{EventType: "direct", ChatID: 8, Text: tpl, Photo: "AgAD", ParseMode: "HTML", Template: true})
	q.add(model.OutboxMessage{EventType: "broadcast", ChatID: 9, Text: "старая {{.name}}", ParseMode: "HTML"})
	drain(t, w, q)

	msgs := srv.Calls("sendMessage")
	if len(msgs) != 2 {
		t.Fatalf("sendMessage: %+v", msgs)
	}
	if got, want := msgs[0].Params.Get("text"), "Привет, <b>&lt;Анна&gt;</b> x&lt;y "; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := msgs[1].Params.Get("text"); got != "старая {{.name}}" {
		t.Fatalf("row without the flag changed: %q", got)
	}
	photos := srv.Calls("sendPhoto")
	if len(photos) != 1 || photos[0].Params.Get("caption") != "Привет, <b>Боб</b> x&lt;y " {
		t.Fatalf("sendPhoto: %+v", photos)
	}
}

func TestWorkerPaymentResultRendersOnDelivery(t *testing.T) {
	srv := tgtest.NewServer(t)
	q := &fakeQueue{}
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var gotKey string
	var gotExp time.Time
	w := New(q, srv.Bot(t), nil, func(_ context.Context, chatID int64, key string, expireAt time.Time, _, _ int) (string, *models.InlineKeyboardMarkup) {
		gotKey, gotExp = key, expireAt
		return "готово " + strconv.FormatInt(chatID, 10), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: "Меню", CallbackData: "menu"}}}}
	})
	q.add(model.OutboxMessage{EventType: "payment_result", ChatID: 7, TextKey: "payment.confirmed", ExpireAt: exp, ParseMode: "HTML"})
	// строка от прошлого деплоя: текст уже готов
	q.add(model.OutboxMessage{EventType: "payment_result", ChatID: 8, Text: "старая", ParseMode: "HTML"})
	drain(t, w, q)

	msgs := srv.Calls("sendMessage")
	if len(msgs) != 2 || msgs[0].Params.Get("text") != "готово 7" || !strings.Contains(msgs[0].Params.Get("reply_markup"), "Меню") ||
		msgs[1].Params.Get("text") != "старая" {
		t.Fatalf("sendMessage: %+v", msgs)
	}
	if gotKey != "payment.confirmed" || !gotExp.Equal(exp) {
		t.Fatalf("notice(%q, %v)", gotKey, gotExp)
	}
}

// grant_days: дни доходят до сборки текста, строка удаляется без записи в счётчики.
func TestWorkerGrantDaysPassesDays(t *testing.T) {
	srv := tgtest.NewServer(t)
	q := &fakeQueue{}
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var gotKey string
	var gotDays int
	w := New(q, srv.Bot(t), nil, func(_ context.Context, _ int64, key string, _ time.Time, days, _ int) (string, *models.InlineKeyboardMarkup) {
		gotKey, gotDays = key, days
		return "дни " + strconv.Itoa(days), nil
	})
	q.add(model.OutboxMessage{EventType: "grant_days", ChatID: 7, TextKey: "grant.days", Days: 14, ExpireAt: exp, ParseMode: "HTML"})
	drain(t, w, q)
	msgs := srv.Calls("sendMessage")
	if len(msgs) != 1 || msgs[0].Params.Get("text") != "дни 14" || gotKey != "grant.days" || gotDays != 14 {
		t.Fatalf("sendMessage: %+v key=%q days=%d", msgs, gotKey, gotDays)
	}
}

func closed(chat int64, msg int, confirmed bool) model.OutboxMessage {
	return model.OutboxMessage{EventType: payflow.EventAdminClosed, ChatID: chat, MessageID: msg, Confirmed: confirmed, Months: 6, Price: 800}
}

func TestWorkerAdminClosed(t *testing.T) {
	srv, q, w := setup(t)
	confirmed := testutil.ToFloat64(observability.Payments.WithLabelValues("confirmed", "6"))
	rubles := testutil.ToFloat64(observability.PaymentsConfirmedRubles.WithLabelValues("6"))
	declined := testutil.ToFloat64(observability.Payments.WithLabelValues("declined", "6"))

	q.add(closed(1, 5, true), closed(1, 6, false), closed(1, 0, true))
	drain(t, w, q)

	edits := srv.Calls("editMessageReplyMarkup")
	if len(edits) != 2 || edits[0].Params.Get("message_id") != "5" || edits[0].Params.Get("chat_id") != "1" ||
		!strings.Contains(edits[0].Params.Get("reply_markup"), `"inline_keyboard":[]`) {
		t.Fatalf("edits: %+v", edits)
	}
	reacts := srv.Calls("setMessageReaction")
	if len(reacts) != 2 || !strings.Contains(reacts[0].Params.Get("reaction"), "👍") || !strings.Contains(reacts[1].Params.Get("reaction"), "👎") {
		t.Fatalf("reactions: %+v", reacts)
	}
	if n := len(srv.Calls("copyMessage")) + len(srv.Calls("sendMessage")); n != 0 {
		t.Fatalf("extra messages: %d", n)
	}
	// метрики — как у решения кнопками, в том числе без сообщения в боте
	if got := testutil.ToFloat64(observability.Payments.WithLabelValues("confirmed", "6")); got != confirmed+2 {
		t.Fatalf("confirmed = %v, was %v", got, confirmed)
	}
	if got := testutil.ToFloat64(observability.PaymentsConfirmedRubles.WithLabelValues("6")); got != rubles+1600 {
		t.Fatalf("rubles = %v, was %v", got, rubles)
	}
	if got := testutil.ToFloat64(observability.Payments.WithLabelValues("declined", "6")); got != declined+1 {
		t.Fatalf("declined = %v, was %v", got, declined)
	}
}

// Кнопок уже нет или сообщение удалено: 400 не мешает очереди, строка уходит.
func TestWorkerAdminClosedBadRequest(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailMethod("editMessageReplyMarkup", 400, "Bad Request: message is not modified")
	q.add(closed(1, 5, true), model.OutboxMessage{EventType: "reminder", ChatID: 9, Text: "дальше"})
	drain(t, w, q)
	if len(srv.Calls("setMessageReaction")) != 1 {
		t.Fatalf("reaction still goes after a 400 on buttons")
	}
	if msgs := srv.Calls("sendMessage"); len(msgs) != 1 || msgs[0].Params.Get("text") != "дальше" {
		t.Fatalf("queue is stuck: %+v", msgs)
	}
}

// 5xx: строка повторяется, после восстановления реакция и снятие кнопок проходят.
func TestWorkerAdminClosedRetries(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailMethod("editMessageReplyMarkup", 500, "Internal")
	q.add(closed(1, 5, false))
	w.backoff = func(int) time.Duration { return time.Millisecond }
	if w.process(t.Context(), q.rows[0]) {
		t.Fatal("failure must keep the row first")
	}
	if q.len() != 1 || len(srv.Calls("setMessageReaction")) != 0 {
		t.Fatalf("row deleted on 5xx: %d", q.len())
	}
	srv.FailMethod("editMessageReplyMarkup", 0, "")
	drain(t, w, q)
	if len(srv.Calls("setMessageReaction")) != 1 {
		t.Fatal("no reaction after recovery")
	}
}

// Уведомления gift.* собирает отдельный хук; его сбой (нет username бота) — повтор, а не потеря ссылки.
func TestWorkerGiftNoticeRetriesOnHookError(t *testing.T) {
	srv := tgtest.NewServer(t)
	q := &fakeQueue{}
	w := New(q, srv.Bot(t), nil, func(context.Context, int64, string, time.Time, int, int) (string, *models.InlineKeyboardMarkup) {
		t.Error("gift row must not go through the payment notice")
		return "", nil
	})
	calls := 0
	w.Gift = func(_ context.Context, m model.OutboxMessage) (string, *models.InlineKeyboardMarkup, error) {
		if calls++; calls < 3 {
			return "", nil, errors.New("getMe failed")
		}
		return "ссылка " + m.GiftCode, nil, nil
	}
	q.add(model.OutboxMessage{EventType: payflow.EventGiftResult, ChatID: 7, TextKey: "gift.ready", GiftCode: "CODE", Months: 3, ParseMode: "HTML"})
	drain(t, w, q)
	msgs := srv.Calls("sendMessage")
	if len(msgs) != 1 || msgs[0].Params.Get("text") != "ссылка CODE" || calls != 3 {
		t.Fatalf("sendMessage: %+v calls=%d", msgs, calls)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// runFor гоняет воркер d и останавливает; лог уходит в буфер.
func runFor(t *testing.T, w *Worker, d time.Duration) string {
	t.Helper()
	w.interval, w.idle = time.Millisecond, time.Millisecond
	w.backoff = func(int) time.Duration { return time.Millisecond }
	buf := &syncBuf{}
	ctx, cancel := context.WithCancel(stlog.Wrap(t.Context(), slog.New(slog.NewTextHandler(buf, nil))))
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	time.Sleep(d)
	cancel()
	<-done
	return buf.String()
}

// Ссылка на подарок не теряется при временном сбое дольше maxAttempts: строка остаётся, ошибка с кодом в логе.
func TestWorkerGiftLinkSurvivesTransientFailure(t *testing.T) {
	q := &fakeQueue{}
	w := New(q, tgtest.NewServer(t).Bot(t), nil, nil)
	calls := 0
	w.Gift = func(context.Context, model.OutboxMessage) (string, *models.InlineKeyboardMarkup, error) {
		calls++
		return "", nil, errors.New("getMe failed")
	}
	dropped := count(payflow.EventGiftResult, "dropped")
	q.add(model.OutboxMessage{EventType: payflow.EventGiftResult, ChatID: 7, TextKey: "gift.ready", GiftCode: "CODE9", Months: 3})
	log := runFor(t, w, 400*time.Millisecond)
	if calls <= maxAttempts || q.len() != 1 || count(payflow.EventGiftResult, "dropped") != dropped {
		t.Fatalf("calls=%d rows=%d", calls, q.len())
	}
	if !strings.Contains(log, "gift link still not delivered") || !strings.Contains(log, "CODE9") {
		t.Fatalf("log: %s", log)
	}
}

// Окончательный отказ Telegram (403) снимает строку, но с error и кодом подарка в логе.
func TestWorkerGiftLinkForbiddenLogged(t *testing.T) {
	srv := tgtest.NewServer(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	q := &fakeQueue{}
	w := New(q, srv.Bot(t), nil, nil)
	w.Gift = func(context.Context, model.OutboxMessage) (string, *models.InlineKeyboardMarkup, error) {
		return "ссылка", nil, nil
	}
	q.add(model.OutboxMessage{EventType: payflow.EventGiftResult, ChatID: 7, TextKey: "gift.ready", GiftCode: "CODE9", Months: 3})
	log := runFor(t, w, 200*time.Millisecond)
	if q.len() != 0 || !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "gift link not delivered") || !strings.Contains(log, "CODE9") {
		t.Fatalf("rows=%d log: %s", q.len(), log)
	}
}

// Первая доставка рассылки с картинкой идёт байтами и запоминает file_id самого большого размера, остальные — по нему.
func TestWorkerPhotoIDUploadsOnceThenFileID(t *testing.T) {
	srv, q, w := setup(t)
	pid := q.addPhoto("PNGDATA")
	for chat := int64(1); chat <= 3; chat++ {
		q.add(model.OutboxMessage{EventType: "broadcast", ChatID: chat, Text: "cap", ParseMode: "HTML", PhotoID: pid.String()})
	}
	drain(t, w, q)
	calls := srv.Calls("sendPhoto")
	if len(calls) != 3 {
		t.Fatalf("sendPhoto calls = %d", len(calls))
	}
	if string(calls[0].Files["photo"]) != "PNGDATA" {
		t.Fatalf("first call was not an upload: %+v", calls[0])
	}
	got := q.photo(pid).fileID
	if !strings.HasPrefix(got, "up-") || strings.HasPrefix(got, "up-small") {
		t.Fatalf("saved file_id = %q, want the largest size", got)
	}
	for _, c := range calls[1:] {
		if c.Files["photo"] != nil || c.Params.Get("photo") != got {
			t.Fatalf("later call must use file_id %q: %+v", got, c)
		}
	}
}

// Отказ Telegram на загрузке не запоминает file_id: следующая строка снова шлёт байты.
func TestWorkerPhotoIDUploadFailureDoesNotPersist(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailMethod("sendPhoto", 400, "Bad Request: wrong file")
	pid := q.addPhoto("PNGDATA")
	q.add(model.OutboxMessage{EventType: "direct", ChatID: 5, Text: "x", PhotoID: pid.String(), DirectID: 1})
	drain(t, w, q)
	if q.photo(pid).fileID != "" || q.setFileCall != 0 || q.direct[1] != model.DirectFailed {
		t.Fatalf("file_id=%q set=%d direct=%v", q.photo(pid).fileID, q.setFileCall, q.direct)
	}
	srv.FailMethod("sendPhoto", 0, "")
	q.add(model.OutboxMessage{EventType: "direct", ChatID: 6, Text: "x", PhotoID: pid.String(), DirectID: 2})
	drain(t, w, q)
	calls := srv.Calls("sendPhoto")
	if last := calls[len(calls)-1]; string(last.Files["photo"]) != "PNGDATA" {
		t.Fatalf("retry after failure must upload bytes again: %+v", last)
	}
	if q.direct[2] != model.DirectSent {
		t.Fatalf("direct = %v", q.direct)
	}
}

// Не удалось записать file_id — сообщение всё равно доставлено, байты уйдут снова.
func TestWorkerPhotoIDSaveFailureStillDelivers(t *testing.T) {
	srv, q, w := setup(t)
	q.setFileErr = errors.New("db down")
	pid := q.addPhoto("PNGDATA")
	q.add(
		model.OutboxMessage{EventType: "direct", ChatID: 5, Text: "x", PhotoID: pid.String(), DirectID: 1},
		model.OutboxMessage{EventType: "direct", ChatID: 6, Text: "x", PhotoID: pid.String(), DirectID: 2},
	)
	drain(t, w, q)
	calls := srv.Calls("sendPhoto")
	if len(calls) != 2 || calls[0].Files["photo"] == nil || calls[1].Files["photo"] == nil || q.direct[1] != model.DirectSent || q.direct[2] != model.DirectSent {
		t.Fatalf("calls=%+v direct=%v", calls, q.direct)
	}
}

// Картинки нет в БД: доставка провалена с error в логе, текст без фото не уходит.
func TestWorkerPhotoIDMissingFails(t *testing.T) {
	srv, q, w := setup(t)
	bid := q.addBroadcast(1)
	q.add(model.OutboxMessage{EventType: "broadcast", ChatID: 5, Text: "x", PhotoID: uuid.NewString(), Broadcast: bid.String()})
	log := runFor(t, w, 200*time.Millisecond)
	if q.len() != 0 || q.broadcast(bid).Failed != 1 || !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "outbox photo is missing") {
		t.Fatalf("rows=%d b=%+v log=%s", q.len(), q.broadcast(bid), log)
	}
	if len(srv.Calls("sendPhoto"))+len(srv.Calls("sendMessage")) != 0 {
		t.Fatal("something was sent without the photo")
	}
}

// «Отправить мне» (text_test): картинка из БД, кнопки и без звука — как у рассылки.
func TestWorkerPhotoIDPreview(t *testing.T) {
	srv, q, w := setup(t)
	pid := q.addPhoto("PNGDATA")
	kb := broadcast.Keyboard([]broadcast.Button{{Text: "Go", URL: "https://example.com"}})
	q.add(model.OutboxMessage{EventType: "text_test", ChatID: 9, Text: "cap", ParseMode: "HTML", PhotoID: pid.String(), Keyboard: kb, Silent: true})
	drain(t, w, q)
	calls := srv.Calls("sendPhoto")
	if len(calls) != 1 || string(calls[0].Files["photo"]) != "PNGDATA" || calls[0].Params.Get("reply_markup") == "" || calls[0].Params.Get("disable_notification") != "true" {
		t.Fatalf("calls: %+v", calls)
	}
}

// Хук Dropped: вызывается, когда строка исчерпала попытки на 5xx/сети и удалена.
func TestWorkerDroppedHookOnExhaustedRetries(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 500, "Internal")
	var mu sync.Mutex
	var got []model.OutboxItem
	w.Dropped = func(_ context.Context, it model.OutboxItem) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, it)
	}
	q.add(model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "hi"})
	drain(t, w, q)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].ChatID != 7 || got[0].EventType != "reminder" {
		t.Fatalf("dropped = %+v", got)
	}
}

// Хук не вызывается ни при успехе, ни при 403/400: получатель недоступен насовсем, повторять напоминание незачем.
func TestWorkerDroppedHookNotCalledOnSuccessOrForbidden(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	srv.FailChat(8, 400, "Bad Request: chat not found")
	calls := 0
	w.Dropped = func(context.Context, model.OutboxItem) { calls++ }
	q.add(
		model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "x"},
		model.OutboxMessage{EventType: "reminder", ChatID: 8, Text: "x"},
		model.OutboxMessage{EventType: "reminder", ChatID: 9, Text: "x"},
	)
	drain(t, w, q)
	if calls != 0 {
		t.Fatalf("hook calls = %d, want 0", calls)
	}
}

func logHas(log string, parts ...string) bool {
	for _, line := range strings.Split(log, "\n") {
		ok := true
		for _, p := range parts {
			if !strings.Contains(line, p) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// Логи доставки: успех пишется, а rejected/dropped называют чат. Рассылка не засоряет лог.
func TestWorkerLogsChatID(t *testing.T) {
	srv, q, w := setup(t)
	srv.FailChat(7, 403, "Forbidden: bot was blocked by the user")
	srv.FailChat(8, 500, "Internal")
	q.add(
		model.OutboxMessage{EventType: "reminder", ChatID: 7, Text: "x"},
		model.OutboxMessage{EventType: "reminder", ChatID: 8, Text: "x"},
		model.OutboxMessage{EventType: "reminder", ChatID: 9, Text: "x"},
		model.OutboxMessage{EventType: "broadcast", ChatID: 10, FromChatID: 1, MessageID: 2, Broadcast: "legacy"},
	)
	log := runFor(t, w, 500*time.Millisecond)
	if q.len() != 0 {
		t.Fatalf("queue not drained: %d, log: %s", q.len(), log)
	}
	for _, want := range [][]string{
		{"outbox message rejected", "chat_id=7"},
		{"outbox send failed", "chat_id=8"},
		{"outbox message dropped", "chat_id=8"},
		{"outbox message sent", "chat_id=9", "event_type=reminder"},
	} {
		if !logHas(log, want...) {
			t.Errorf("no log line with %v\n%s", want, log)
		}
	}
	if logHas(log, "outbox message sent", "chat_id=10") {
		t.Errorf("broadcast must not be logged per message\n%s", log)
	}
}
