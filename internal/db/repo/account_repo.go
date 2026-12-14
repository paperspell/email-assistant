package repo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/paperspell/email-assistant/internal/domain"
	"github.com/paperspell/email-assistant/internal/pkg/errx"
)

// AccountRepo provides persistence for configured email accounts.
type AccountRepo struct {
	db *sql.DB
}

// NewAccountRepo creates an AccountRepo backed by db.
func NewAccountRepo(db *sql.DB) *AccountRepo {
	return &AccountRepo{db: db}
}

const accountColumns = `id, name, email, imap_host, imap_port, imap_username,
	imap_password, tls, poll_interval, auth_type, enabled,
	oauth_refresh_token, oauth_access_token, oauth_token_expiry, digest_time, backfill_window,
	focus, aliases, digest_enabled, bot_handles, telegram_chat_id`

// List returns all accounts ordered by creation time.
func (r *AccountRepo) List(ctx context.Context) ([]domain.Account, error) {
	return r.query(ctx, `SELECT `+accountColumns+` FROM accounts ORDER BY created_at`)
}

// ListEnabled returns only accounts that are enabled.
func (r *AccountRepo) ListEnabled(ctx context.Context) ([]domain.Account, error) {
	return r.query(ctx, `SELECT `+accountColumns+` FROM accounts WHERE enabled = 1 ORDER BY created_at`)
}

// Get retrieves a single account by id, email, or name.
// Returns nil, nil if no account matches.
func (r *AccountRepo) Get(ctx context.Context, ref string) (*domain.Account, error) {
	const q = `SELECT ` + accountColumns + `
		FROM accounts WHERE id = ? OR email = ? OR name = ? LIMIT 1`
	a, err := r.scan(r.db.QueryRowContext(ctx, q, ref, ref, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Upsert inserts or updates an account, keyed by id.
func (r *AccountRepo) Upsert(ctx context.Context, a domain.Account) error {
	if a.AuthType == "" {
		a.AuthType = domain.AuthPassword
	}
	const q = `
		INSERT INTO accounts
			(id, name, email, imap_host, imap_port, imap_username,
			 imap_password, tls, poll_interval, auth_type, enabled,
			 oauth_refresh_token, oauth_access_token, oauth_token_expiry, digest_time, backfill_window,
			 focus, aliases, digest_enabled, bot_handles, telegram_chat_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			name          = excluded.name,
			email         = excluded.email,
			imap_host     = excluded.imap_host,
			imap_port     = excluded.imap_port,
			imap_username = excluded.imap_username,
			imap_password = excluded.imap_password,
			tls           = excluded.tls,
			poll_interval = excluded.poll_interval,
			auth_type     = excluded.auth_type,
			enabled       = excluded.enabled,
			oauth_refresh_token = excluded.oauth_refresh_token,
			oauth_access_token  = excluded.oauth_access_token,
			oauth_token_expiry  = excluded.oauth_token_expiry,
			digest_time         = excluded.digest_time,
			backfill_window     = excluded.backfill_window,
			focus               = excluded.focus,
			aliases             = excluded.aliases,
			digest_enabled      = excluded.digest_enabled,
			bot_handles         = excluded.bot_handles,
			telegram_chat_id    = excluded.telegram_chat_id
	`
	_, err := r.db.ExecContext(ctx, q,
		a.ID, a.Name, a.Email, a.Host, a.Port, a.Username,
		a.Password, boolToInt(a.TLS), a.PollInterval.String(), a.AuthType, boolToInt(a.Enabled),
		a.OAuthRefreshToken, a.OAuthAccessToken, nullableTime(a.OAuthTokenExpiry), a.DigestTime,
		a.BackfillWindow.String(),
		a.Focus, strings.Join(a.Aliases, ","), boolToInt(a.DigestEnabled), strings.Join(a.BotHandles, ","),
		a.TelegramChatID,
	)
	if err != nil {
		return fmt.Errorf("upsert account: %w", err)
	}
	return nil
}

// UpdateTokens writes only the OAuth token columns for an account. Used by the
// refreshing token source so a token refresh does not rewrite the whole row.
func (r *AccountRepo) UpdateTokens(
	ctx context.Context, id, accessToken, refreshToken string, expiry time.Time,
) error {
	const q = `UPDATE accounts SET
		oauth_access_token  = ?,
		oauth_refresh_token = ?,
		oauth_token_expiry  = ?
		WHERE id = ?`
	if _, err := r.db.ExecContext(ctx, q, accessToken, refreshToken, nullableTime(expiry), id); err != nil {
		return fmt.Errorf("update account tokens: %w", err)
	}
	return nil
}

// Delete removes the account with the given id.
func (r *AccountRepo) Delete(ctx context.Context, id string) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete account: %w", err)
	}
	return nil
}

// accountEmails and accountDigests select the ids of an account's emails and
// digests, for rows that point at them rather than at the account.
const (
	accountEmails  = `SELECT id FROM emails WHERE account_id = ?`
	accountDigests = `SELECT id FROM digests WHERE account_id = ?`
)

// purgeSteps lists, in a foreign-key-safe order, every table that holds data of
// an account. Rows that reference emails or digests go before those rows.
var purgeSteps = []struct{ table, query string }{
	{"classifications", `DELETE FROM classifications WHERE email_id IN (` + accountEmails + `)`},
	{"llm_audit_log", `DELETE FROM llm_audit_log WHERE email_id IN (` + accountEmails + `)`},
	{"digest_items", `DELETE FROM digest_items
		WHERE digest_id IN (` + accountDigests + `) OR email_id IN (` + accountEmails + `)`},
	{"digest_messages", `DELETE FROM digest_messages WHERE digest_id IN (` + accountDigests + `)`},
	{"digests", `DELETE FROM digests WHERE account_id = ?`},
	{"pending_actions", `DELETE FROM pending_actions WHERE account_id = ?`},
	{"senders", `DELETE FROM senders WHERE account_id = ?`},
	{"domains", `DELETE FROM domains WHERE account_id = ?`},
	{"filter_rules", `DELETE FROM filter_rules WHERE account_id = ?`},
	{"llm_clauses", `DELETE FROM llm_clauses WHERE account_id = ?`},
	{"emails", `DELETE FROM emails WHERE account_id = ?`},
	{"sync_state", `DELETE FROM sync_state WHERE account_id = ?`},
}

// PurgeData removes everything stored for an account except the account row:
// its emails together with their classifications, LLM audit entries and digest
// items, its digests, pending Telegram actions, learned sender and domain
// scores, filter rules, LLM clauses and sync state. It runs in one transaction,
// so a failure leaves the data as it was. Call Delete to remove the account.
func (r *AccountRepo) PurgeData(ctx context.Context, accountID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return errx.Wrap(ctx, err, "begin purge transaction", "accountID", accountID)
	}
	defer tx.Rollback() //nolint:errcheck

	for _, step := range purgeSteps {
		args := make([]any, strings.Count(step.query, "?"))
		for i := range args {
			args[i] = accountID
		}
		if _, err := tx.ExecContext(ctx, step.query, args...); err != nil {
			return errx.Wrap(ctx, err, "purge account data", "table", step.table, "accountID", accountID)
		}
	}
	if err := tx.Commit(); err != nil {
		return errx.Wrap(ctx, err, "commit purge", "accountID", accountID)
	}
	return nil
}

// SetEnabled toggles whether an account is polled.
func (r *AccountRepo) SetEnabled(ctx context.Context, id string, enabled bool) error {
	if _, err := r.db.ExecContext(ctx,
		`UPDATE accounts SET enabled = ? WHERE id = ?`, boolToInt(enabled), id); err != nil {
		return fmt.Errorf("set account enabled: %w", err)
	}
	return nil
}

func (r *AccountRepo) query(ctx context.Context, q string, args ...any) ([]domain.Account, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query accounts: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var accounts []domain.Account
	for rows.Next() {
		a, err := r.scan(rows)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate accounts: %w", err)
	}
	return accounts, nil
}

// splitAliases parses the comma-separated aliases column, dropping blanks.
func splitAliases(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// rowScanner is satisfied by both *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func (r *AccountRepo) scan(s rowScanner) (*domain.Account, error) {
	var (
		a                                   domain.Account
		tls, enabled, digestEnabled         int
		pollStr, backfillStr, aliases, bots string
		expiry                              sql.NullString
	)
	if err := s.Scan(
		&a.ID, &a.Name, &a.Email, &a.Host, &a.Port, &a.Username,
		&a.Password, &tls, &pollStr, &a.AuthType, &enabled,
		&a.OAuthRefreshToken, &a.OAuthAccessToken, &expiry, &a.DigestTime, &backfillStr,
		&a.Focus, &aliases, &digestEnabled, &bots, &a.TelegramChatID,
	); err != nil {
		return nil, err
	}
	a.Aliases = splitAliases(aliases)
	a.BotHandles = splitAliases(bots)
	a.DigestEnabled = digestEnabled != 0

	d, err := time.ParseDuration(pollStr)
	if err != nil {
		return nil, fmt.Errorf("parse poll_interval %q for account %q: %w", pollStr, a.ID, err)
	}
	a.PollInterval = d
	if backfillStr != "" {
		if a.BackfillWindow, err = time.ParseDuration(backfillStr); err != nil {
			return nil, fmt.Errorf("parse backfill_window %q for account %q: %w", backfillStr, a.ID, err)
		}
	}
	a.TLS = tls != 0
	a.Enabled = enabled != 0
	if expiry.Valid && expiry.String != "" {
		if a.OAuthTokenExpiry, err = time.Parse(time.RFC3339, expiry.String); err != nil {
			return nil, fmt.Errorf("parse oauth_token_expiry %q for account %q: %w", expiry.String, a.ID, err)
		}
	}
	if a.AuthType == "" {
		a.AuthType = domain.AuthPassword
	}
	return &a, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullableTime returns nil for the zero time (stored as NULL) or an RFC3339
// string otherwise, matching how other timestamps are persisted.
func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}
