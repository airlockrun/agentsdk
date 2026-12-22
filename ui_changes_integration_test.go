//go:build airlockplatformintegration

package agentsdk

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func uiChangeDatabase(t *testing.T) (*Agent, *UIChangeTopic) {
	t.Helper()
	dsn := os.Getenv("AIRLOCK_PLATFORM_TEST_DB_URL")
	if dsn == "" {
		t.Fatal("explicit disposable AIRLOCK_PLATFORM_TEST_DB_URL is required")
	}
	root, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "ui_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := root.ExecContext(t.Context(), "CREATE SCHEMA "+pq.QuoteIdentifier(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = root.ExecContext(context.Background(), "DROP SCHEMA "+pq.QuoteIdentifier(schema)+" CASCADE")
		root.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("connect_timeout", "3")
	query.Set("application_name", schema)
	u.RawQuery = query.Encode()
	database, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	a := New(Config{Description: "UI changes fixture"})
	h := a.RegisterUIChangeTopic("word")
	a.phase, a.agentID, a.databaseURL, a.db.db = agentRunning, uuid.NewString(), u.String(), database
	t.Cleanup(func() {
		if a.runtimeAvailable() {
			if err := a.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	if err := a.initializeUIChanges(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE fixture_words (user_id uuid PRIMARY KEY, word text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return a, h
}

func uiChangeCaller(ctx context.Context, a *Agent, user string) context.Context {
	human := &wire.CallerUser{ID: user, PlatformMember: true}
	return contextWithLazyRun(ctx, &lazyRun{agent: a, caller: callerFromWire(wire.Caller{Kind: "user", Access: wire.AccessUser,
		User: human, Initiator: human, Origin: wire.CallerOrigin{Interface: "http", Execution: "request"}})})
}

func setUIWord(ctx context.Context, a *Agent, h *UIChangeTopic, user, word string, rollback bool) error {
	return a.DB().Transaction(ctx, nil, func(tx DBTX) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_words (user_id, word) VALUES ($1,$2)
			ON CONFLICT (user_id) DO UPDATE SET word=EXCLUDED.word`, user, word); err != nil {
			return err
		}
		if err := h.Publish(ctx, tx, user); err != nil {
			return err
		}
		if rollback {
			return errors.New("intentional rollback")
		}
		return nil
	})
}

func openUIChangeStream(t *testing.T, a *Agent, user string) (<-chan wire.UIChange, context.CancelFunc) {
	t.Helper()
	return openUIChangeTopics(t, a, user, []string{"word"})
}

func openUIChangeTopics(t *testing.T, a *Agent, user string, topics []string) (<-chan wire.UIChange, context.CancelFunc) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(uiChangeCaller(r.Context(), a, user))
		if err := a.streamUIChanges(w, r); err != nil && r.Context().Err() == nil {
			t.Errorf("stream: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"?"+url.Values{"topic": topics}.Encode(), nil)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("stream status %d", response.StatusCode)
	}
	events := make(chan wire.UIChange, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		for scanner.Scan() {
			if !strings.HasPrefix(scanner.Text(), "data: ") {
				continue
			}
			var event wire.UIChange
			if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &event); err != nil {
				return
			}
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return events, stop
}

func uiChangeNext(t *testing.T, events <-chan wire.UIChange) wire.UIChange {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("missing change")
		return wire.UIChange{}
	}
}

func sharedUIReplica(t *testing.T, runtime *Agent) (*Agent, *UIChangeTopic, *SharedUIChangeTopic) {
	t.Helper()
	db, err := sql.Open("postgres", runtime.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	a := New(Config{Description: "shared UI replica"})
	personal := a.RegisterUIChangeTopic("word")
	shared := a.RegisterSharedUIChangeTopic("board")
	a.phase, a.agentID, a.databaseURL, a.db.db = agentRunning, runtime.agentID, runtime.databaseURL, db
	t.Cleanup(func() {
		if !a.runtimeAvailable() {
			return
		}
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := a.initializeUIChanges(t.Context()); err != nil {
		t.Fatal(err)
	}
	return a, personal, shared
}

func TestUIChangesSharedAndPersonal(t *testing.T) {
	ctx := t.Context()
	runtime, _ := uiChangeDatabase(t)
	var absent bool
	if err := runtime.DB().QueryRowContext(ctx, `SELECT to_regclass('_airlock_ui_shared_changes_v1') IS NULL`).Scan(&absent); err != nil || !absent {
		t.Fatalf("personal-only app shared table absent = %t, %v", absent, err)
	}
	a, personal, shared := sharedUIReplica(t, runtime)
	b, _, _ := sharedUIReplica(t, runtime)
	previewRuntime, _ := uiChangeDatabase(t)
	preview, _, previewTopic := sharedUIReplica(t, previewRuntime)
	userA, userB := uuid.NewString(), uuid.NewString()
	// A deployment can change a declaration's scope. Stale rows from the
	// opposite scope must not be visible, even on a mixed stream.
	if _, err := a.DB().ExecContext(ctx, `INSERT INTO _airlock_ui_changes_v1 VALUES ($1, 'board', $2)`, userB, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB().ExecContext(ctx, `INSERT INTO _airlock_ui_shared_changes_v1 VALUES ('word', $1)`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	topics := []string{"word", "board"}
	first, _ := openUIChangeTopics(t, a, userA, topics)
	second, _ := openUIChangeTopics(t, b, userB, topics)
	for _, events := range []<-chan wire.UIChange{first, second} {
		for _, topic := range []string{"board", "word"} {
			if got := uiChangeNext(t, events); got != (wire.UIChange{Topic: topic}) {
				t.Fatalf("unexpected initial event: %+v", got)
			}
		}
	}
	rollback := errors.New("rollback")
	publish := func(tx DBTX) error {
		if err := previewTopic.Publish(ctx, tx); err == nil {
			t.Fatal("foreign transaction accepted")
		}
		if err := personal.Publish(ctx, tx, userA); err != nil {
			return err
		}
		return shared.Publish(ctx, tx)
	}
	if err := a.DB().Transaction(ctx, nil, func(tx DBTX) error {
		if err := publish(tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	var count int
	if err := b.DB().QueryRowContext(ctx, `SELECT count(*) FROM _airlock_ui_shared_changes_v1 WHERE topic='board'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back shared rows = %d, %v", count, err)
	}
	if err := a.DB().Transaction(ctx, nil, publish); err != nil {
		t.Fatal(err)
	}
	board := uiChangeNext(t, first)
	if got := uiChangeNext(t, second); got != board || board.Topic != "board" || board.Revision == "" {
		t.Fatalf("shared revisions diverged: %+v, %+v", board, got)
	}
	if got := uiChangeNext(t, first); got.Topic != "word" || got.Revision == "" {
		t.Fatalf("missing private revision: %+v", got)
	}
	if err := a.DB().Transaction(ctx, nil, func(tx DBTX) error { return shared.Publish(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	latest := uiChangeNext(t, second)
	if latest.Topic != "board" || latest.Revision == board.Revision || latest != uiChangeNext(t, first) {
		t.Fatalf("private leak or wrong shared revision: %+v", latest)
	}
	restarted, _, _ := sharedUIReplica(t, runtime)
	resume, _ := openUIChangeTopics(t, restarted, userB, topics)
	if uiChangeNext(t, resume) != latest || uiChangeNext(t, resume) != (wire.UIChange{Topic: "word"}) {
		t.Fatal("restart lost shared revision or leaked private revision")
	}
	isolated, _ := openUIChangeTopics(t, preview, userA, []string{"board"})
	if got := uiChangeNext(t, isolated); got != (wire.UIChange{Topic: "board"}) {
		t.Fatalf("shared revision crossed into preview: %+v", got)
	}
	if err := preview.DB().Transaction(ctx, nil, func(tx DBTX) error { return previewTopic.Publish(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	if got := uiChangeNext(t, isolated); got.Revision == "" || got == latest {
		t.Fatalf("preview event = %+v", got)
	}
}

func TestUIChangesCommitRollbackReplicasAndRestart(t *testing.T) {
	a, h := uiChangeDatabase(t)
	userA, userB := uuid.NewString(), uuid.NewString()
	first, stop := openUIChangeStream(t, a, userA)
	second, _ := openUIChangeStream(t, a, userA)
	other, _ := openUIChangeStream(t, a, userB)
	for _, events := range []<-chan wire.UIChange{first, second, other} {
		if event := uiChangeNext(t, events); event.Topic != "word" || event.Revision != "" {
			t.Fatalf("initial = %+v", event)
		}
	}
	if err := setUIWord(t.Context(), a, h, userA, "rolled-back", true); err == nil {
		t.Fatal("rollback committed")
	}
	var count int
	if err := a.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM _airlock_ui_changes_v1").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rollback intent remains: %d, %v", count, err)
	}
	select {
	case event := <-first:
		t.Fatalf("rollback event: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if err := setUIWord(t.Context(), a, h, userA, "updated", false); err != nil {
		t.Fatal(err)
	}
	changed := uiChangeNext(t, first)
	if event := uiChangeNext(t, second); event != changed || event.Revision == "" {
		t.Fatalf("replica read = %+v, expected %+v", event, changed)
	}
	select {
	case event := <-other:
		t.Fatalf("other user's event: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	stop()
	// A new SDK process object uses the same durable app database and identity.
	restarted := New(Config{Description: "restarted"})
	restarted.RegisterUIChangeTopic("word")
	restarted.phase, restarted.agentID, restarted.databaseURL, restarted.db.db = agentRunning, a.agentID, a.databaseURL, a.db.db
	t.Cleanup(restarted.stopUIChanges)
	if err := restarted.initializeUIChanges(t.Context()); err != nil {
		t.Fatal(err)
	}
	resume, _ := openUIChangeStream(t, restarted, userA)
	if event := uiChangeNext(t, resume); event != changed {
		t.Fatalf("restart lost revision: %+v", event)
	}
	var word string
	if err := restarted.DB().QueryRowContext(t.Context(), "SELECT word FROM fixture_words WHERE user_id=$1", userA).Scan(&word); err != nil || word != "updated" {
		t.Fatalf("word = %q, %v", word, err)
	}
	// Duplicate notifications do not produce repeated revisions.
	if _, err := a.DB().ExecContext(t.Context(), "SELECT pg_notify($1, '')", a.uiChangeChannel()); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-resume:
		t.Fatalf("duplicate event: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if err := setUIWord(t.Context(), a, h, userA, "cross-replica", false); err != nil {
		t.Fatal(err)
	}
	latest := uiChangeNext(t, resume)
	if original := uiChangeNext(t, second); original != latest || latest.Revision == changed.Revision {
		t.Fatalf("independent SDK listeners diverged: %+v, %+v", original, latest)
	}
}

func TestUIChangesConcurrentTransactionsAndDeploymentIsolation(t *testing.T) {
	a, h := uiChangeDatabase(t)
	preview, previewTopic := uiChangeDatabase(t)
	user := uuid.NewString()
	if err := a.DB().Transaction(t.Context(), nil, func(tx DBTX) error {
		if err := previewTopic.Publish(t.Context(), tx, user); err == nil {
			t.Fatal("another deployment's transaction accepted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, _ := openUIChangeStream(t, a, user)
	previewEvents, _ := openUIChangeStream(t, preview, user)
	uiChangeNext(t, events)
	uiChangeNext(t, previewEvents)
	var workers sync.WaitGroup
	for i := 0; i < 12; i++ {
		workers.Go(func() {
			if err := setUIWord(t.Context(), a, h, user, fmt.Sprint(i), false); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	var revision string
	if err := a.DB().QueryRowContext(t.Context(), "SELECT revision::text FROM _airlock_ui_changes_v1 WHERE user_id=$1", user).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	for uiChangeNext(t, events).Revision != revision {
	}
	select {
	case event := <-previewEvents:
		t.Fatalf("production crossed preview: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if err := setUIWord(t.Context(), preview, previewTopic, user, "preview", false); err != nil {
		t.Fatal(err)
	}
	if event := uiChangeNext(t, previewEvents); event.Revision == revision {
		t.Fatal("deployment revision reused")
	}
}

func TestUIChangesListenerReconnectAndShutdown(t *testing.T) {
	runtime, _ := uiChangeDatabase(t)
	a, personal, shared := sharedUIReplica(t, runtime)
	user := uuid.NewString()
	events, _ := openUIChangeTopics(t, a, user, []string{"board", "word"})
	uiChangeNext(t, events)
	uiChangeNext(t, events)
	u, err := url.Parse(a.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := a.DB().QueryRowContext(t.Context(), `SELECT pid FROM pg_stat_activity WHERE application_name=$1 AND query LIKE 'LISTEN %'`, u.Query().Get("application_name")).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB().ExecContext(t.Context(), "SELECT pg_terminate_backend($1)", pid); err != nil {
		t.Fatal(err)
	}
	if err := a.DB().Transaction(t.Context(), nil, func(tx DBTX) error {
		if err := personal.Publish(t.Context(), tx, user); err != nil {
			return err
		}
		return shared.Publish(t.Context(), tx)
	}); err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{"board", "word"} {
		if event := uiChangeNext(t, events); event.Topic != topic || event.Revision == "" {
			t.Fatalf("reconnect lost %s revision: %+v", topic, event)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(a.uiChangeStreams) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(a.uiChangeStreams) != 0 {
		t.Fatal("Close retained live streams")
	}
}
