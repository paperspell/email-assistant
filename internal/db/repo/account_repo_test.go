package repo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paperspell/email-assistant/internal/db"
	"github.com/paperspell/email-assistant/internal/domain"
	"github.com/paperspell/email-assistant/internal/pkg/timex"
)

func setupAccountRepo(t *testing.T) *AccountRepo {
	t.Helper()
	sqlDB, err := db.Open(":memory:", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Migrate(context.Background(), sqlDB))
	return NewAccountRepo(sqlDB)
}

func sampleAccount(email string) domain.Account {
	return domain.Account{
		ID:           email,
		Name:         "Test",
		Email:        email,
		Host:         "imap.example.com",
		Port:         993,
		Username:     email,
		Password:     "secret",
		TLS:          true,
		PollInterval: 90 * time.Second,
		AuthType:     domain.AuthPassword,
		Enabled:      true,
	}
}

func TestAccountRepo_UpsertGetRoundTrip(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	in := sampleAccount("a@example.com")
	require.NoError(t, r.Upsert(ctx, in))

	got, err := r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, in, *got)
}

func TestAccountRepo_GetByName(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("a@example.com")))

	got, err := r.Get(ctx, "Test")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "a@example.com", got.Email)
}

func TestAccountRepo_GetMissingReturnsNil(t *testing.T) {
	r := setupAccountRepo(t)
	got, err := r.Get(context.Background(), "nobody@example.com")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestAccountRepo_UpsertUpdates(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("a@example.com")))

	updated := sampleAccount("a@example.com")
	updated.Host = "imap.changed.com"
	updated.Port = 143
	require.NoError(t, r.Upsert(ctx, updated))

	got, err := r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	assert.Equal(t, "imap.changed.com", got.Host)
	assert.Equal(t, 143, got.Port)

	all, err := r.List(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 1, "upsert must not duplicate")
}

func TestAccountRepo_ListEnabled(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("on@example.com")))
	off := sampleAccount("off@example.com")
	off.Enabled = false
	require.NoError(t, r.Upsert(ctx, off))

	all, err := r.List(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	enabled, err := r.ListEnabled(ctx)
	require.NoError(t, err)
	require.Len(t, enabled, 1)
	assert.Equal(t, "on@example.com", enabled[0].Email)
}

func TestAccountRepo_SetEnabled(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("a@example.com")))

	require.NoError(t, r.SetEnabled(ctx, "a@example.com", false))
	got, err := r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	assert.False(t, got.Enabled)

	require.NoError(t, r.SetEnabled(ctx, "a@example.com", true))
	got, err = r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	assert.True(t, got.Enabled)
}

func TestAccountRepo_Delete(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("a@example.com")))
	require.NoError(t, r.Delete(ctx, "a@example.com"))

	got, err := r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestAccountRepo_OAuthTokenRoundTrip(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	acc := sampleAccount("g@example.com")
	acc.AuthType = domain.AuthOAuth
	acc.Password = ""
	acc.OAuthRefreshToken = "refresh-xyz"
	acc.OAuthAccessToken = "access-abc"
	acc.OAuthTokenExpiry = time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, r.Upsert(ctx, acc))

	got, err := r.Get(ctx, "g@example.com")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, domain.AuthOAuth, got.AuthType)
	assert.Equal(t, "refresh-xyz", got.OAuthRefreshToken)
	assert.Equal(t, "access-abc", got.OAuthAccessToken)
	assert.True(t, acc.OAuthTokenExpiry.Equal(got.OAuthTokenExpiry), "expiry round-trips")
}

func TestAccountRepo_UpdateTokensOnlyTouchesTokens(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	acc := sampleAccount("g@example.com")
	acc.AuthType = domain.AuthOAuth
	acc.OAuthRefreshToken = "r1"
	acc.OAuthAccessToken = "a1"
	require.NoError(t, r.Upsert(ctx, acc))

	newExpiry := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, r.UpdateTokens(ctx, "g@example.com", "a2", "r2", newExpiry))

	got, err := r.Get(ctx, "g@example.com")
	require.NoError(t, err)
	assert.Equal(t, "a2", got.OAuthAccessToken)
	assert.Equal(t, "r2", got.OAuthRefreshToken)
	assert.True(t, newExpiry.Equal(got.OAuthTokenExpiry))
	// Non-token fields are untouched.
	assert.Equal(t, "imap.example.com", got.Host)
	assert.Equal(t, "Test", got.Name)
}

func TestAccountRepo_UpsertDefaultsAuthType(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	acc := sampleAccount("a@example.com")
	acc.AuthType = "" // unset
	require.NoError(t, r.Upsert(ctx, acc))

	got, err := r.Get(ctx, "a@example.com")
	require.NoError(t, err)
	assert.Equal(t, domain.AuthPassword, got.AuthType)
}

func TestAccountRepo_FocusFieldsRoundTrip(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()

	a := sampleAccount("work@viber.com")
	a.Focus = "only mail addressed to me, or tickets and documents that mention me"
	a.Aliases = []string{"Aliaksei", "aliaksei.novikau", "@anovikau"}
	a.DigestEnabled = false
	a.BotHandles = []string{"aicode", "renovate"}
	require.NoError(t, r.Upsert(ctx, a))

	got, err := r.Get(ctx, "work@viber.com")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, a.Focus, got.Focus)
	assert.Equal(t, []string{"Aliaksei", "aliaksei.novikau", "@anovikau"}, got.Aliases)
	assert.False(t, got.DigestEnabled)
	assert.Equal(t, []string{"aicode", "renovate"}, got.BotHandles)
}

func TestAccountRepo_AliasesToleratePaddingAndBlanks(t *testing.T) {
	// The wizard takes aliases as free text; " a, ,b " must not yield an empty
	// alias, which would match every message.
	assert.Equal(t, []string{"a", "b"}, splitAliases(" a, ,b "))
	assert.Nil(t, splitAliases(""))
}

func TestAccountRepo_TelegramChatRoundTrip(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	a := sampleAccount("friend@gmail.com")
	a.TelegramChatID = 555_000_111
	require.NoError(t, r.Upsert(ctx, a))

	got, err := r.Get(ctx, "friend@gmail.com")
	require.NoError(t, err)
	assert.Equal(t, int64(555_000_111), got.TelegramChatID)

	// An account without its own chat stays on the main one.
	require.NoError(t, r.Upsert(ctx, sampleAccount("me@gmail.com")))
	mine, err := r.Get(ctx, "me@gmail.com")
	require.NoError(t, err)
	assert.Zero(t, mine.TelegramChatID)
}

// seedAccountData writes one row into every table that holds data of the
// account, with ids prefixed by the account id so two accounts never collide.
// n keeps the globally unique Telegram ids apart.
func seedAccountData(t *testing.T, r *AccountRepo, acc string, n int64) {
	t.Helper()
	ctx := context.Background()
	now := timex.NowUTC().Format(time.RFC3339)
	email, digest := acc+"-email", acc+"-digest"
	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO emails (id, account_id, message_uid, date, received_at) VALUES (?, ?, ?, ?, ?)`,
			[]any{email, acc, n, now, now}},
		{`INSERT INTO classifications (id, email_id, level, classified_at) VALUES (?, ?, 'high', ?)`,
			[]any{acc + "-cls", email, now}},
		{`INSERT INTO llm_audit_log (id, email_id, provider, model, content_mode, bytes_sent, created_at)
			VALUES (?, ?, 'gemini', 'm', 'headers_only', 10, ?)`,
			[]any{acc + "-audit", email, now}},
		{`INSERT INTO digests (id, account_id, digest_date, tg_message_id, sent_at) VALUES (?, ?, '2026-12-14', ?, ?)`,
			[]any{digest, acc, n, now}},
		{`INSERT INTO digest_messages (digest_id, part_no, tg_message_id, tg_chat_id) VALUES (?, 1, ?, 1)`,
			[]any{digest, n}},
		{`INSERT INTO digest_items (digest_id, seq_no, email_id) VALUES (?, 1, ?)`,
			[]any{digest, email}},
		{`INSERT INTO pending_actions (chat_id, kind, email_id, account_id, created_at) VALUES (?, 'clause', ?, ?, ?)`,
			[]any{n, email, acc, now}},
		{`INSERT INTO senders (id, account_id, email, updated_at) VALUES (?, ?, 'sender@example.com', ?)`,
			[]any{acc + "-sender", acc, now}},
		{`INSERT INTO domains (id, account_id, domain, updated_at) VALUES (?, ?, 'example.com', ?)`,
			[]any{acc + "-domain", acc, now}},
		{`INSERT INTO filter_rules (id, account_id, type, value) VALUES (?, ?, 'sender', 'sender@example.com')`,
			[]any{acc + "-rule", acc}},
		{`INSERT INTO llm_clauses (id, account_id, text) VALUES (?, ?, 'invoices matter')`,
			[]any{acc + "-clause", acc}},
		{`INSERT INTO sync_state (account_id, last_uid, synced_at) VALUES (?, ?, ?)`,
			[]any{acc, n, now}},
	}
	for _, s := range stmts {
		_, err := r.db.ExecContext(ctx, s.query, s.args...)
		require.NoError(t, err, s.query)
	}
}

// accountRowCounts counts, per table, the rows that belong to the account.
func accountRowCounts(t *testing.T, r *AccountRepo, acc string) map[string]int {
	t.Helper()
	email, digest := acc+"-email", acc+"-digest"
	queries := map[string]struct {
		query string
		arg   string
	}{
		"emails":          {`SELECT COUNT(*) FROM emails WHERE account_id = ?`, acc},
		"classifications": {`SELECT COUNT(*) FROM classifications WHERE email_id = ?`, email},
		"llm_audit_log":   {`SELECT COUNT(*) FROM llm_audit_log WHERE email_id = ?`, email},
		"digests":         {`SELECT COUNT(*) FROM digests WHERE account_id = ?`, acc},
		"digest_messages": {`SELECT COUNT(*) FROM digest_messages WHERE digest_id = ?`, digest},
		"digest_items":    {`SELECT COUNT(*) FROM digest_items WHERE digest_id = ?`, digest},
		"pending_actions": {`SELECT COUNT(*) FROM pending_actions WHERE account_id = ?`, acc},
		"senders":         {`SELECT COUNT(*) FROM senders WHERE account_id = ?`, acc},
		"domains":         {`SELECT COUNT(*) FROM domains WHERE account_id = ?`, acc},
		"filter_rules":    {`SELECT COUNT(*) FROM filter_rules WHERE account_id = ?`, acc},
		"llm_clauses":     {`SELECT COUNT(*) FROM llm_clauses WHERE account_id = ?`, acc},
		"sync_state":      {`SELECT COUNT(*) FROM sync_state WHERE account_id = ?`, acc},
	}
	counts := make(map[string]int, len(queries))
	for table, q := range queries {
		counts[table] = countRows(t, r, q.query, q.arg)
	}
	return counts
}

func countRows(t *testing.T, r *AccountRepo, query, arg string) int {
	t.Helper()
	var n int
	require.NoError(t, r.db.QueryRowContext(context.Background(), query, arg).Scan(&n), query)
	return n
}

func TestAccountRepo_PurgeDataRemovesEverythingOfTheAccountOnly(t *testing.T) {
	// Classifications and the LLM audit log reference emails by foreign key:
	// deleting the emails first used to fail with "FOREIGN KEY constraint
	// failed" for any account whose mail had been classified.
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("gone@example.com")))
	require.NoError(t, r.Upsert(ctx, sampleAccount("kept@example.com")))
	seedAccountData(t, r, "gone@example.com", 1)
	seedAccountData(t, r, "kept@example.com", 2)

	require.NoError(t, r.PurgeData(ctx, "gone@example.com"))

	for table, n := range accountRowCounts(t, r, "gone@example.com") {
		assert.Zero(t, n, "purged account still has rows in %s", table)
	}
	for table, n := range accountRowCounts(t, r, "kept@example.com") {
		assert.Equal(t, 1, n, "other account lost its row in %s", table)
	}
	// PurgeData leaves the account row to Delete.
	got, err := r.Get(ctx, "gone@example.com")
	require.NoError(t, err)
	assert.NotNil(t, got)
}

func TestAccountRepo_PurgeDataIsAllOrNothing(t *testing.T) {
	r := setupAccountRepo(t)
	ctx := context.Background()
	require.NoError(t, r.Upsert(ctx, sampleAccount("a@example.com")))
	seedAccountData(t, r, "a@example.com", 1)
	// Break the last step so the purge fails after deleting everything else.
	_, err := r.db.ExecContext(ctx, `DROP TABLE sync_state`)
	require.NoError(t, err)

	require.Error(t, r.PurgeData(ctx, "a@example.com"))

	for _, q := range []struct{ query, arg string }{
		{`SELECT COUNT(*) FROM emails WHERE account_id = ?`, "a@example.com"},
		{`SELECT COUNT(*) FROM classifications WHERE email_id = ?`, "a@example.com-email"},
		{`SELECT COUNT(*) FROM senders WHERE account_id = ?`, "a@example.com"},
	} {
		assert.Equal(t, 1, countRows(t, r, q.query, q.arg), "a failed purge must roll back: %s", q.query)
	}
}
