package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/paperspell/email-assistant/internal/auth/keychain"
	"github.com/paperspell/email-assistant/internal/auth/oauth"
	"github.com/paperspell/email-assistant/internal/config"
	"github.com/paperspell/email-assistant/internal/db"
	"github.com/paperspell/email-assistant/internal/db/repo"
	"github.com/paperspell/email-assistant/internal/domain"
	"github.com/paperspell/email-assistant/internal/filter"
	"github.com/paperspell/email-assistant/internal/pkg/idx"
)

// maxAccountBackfill bounds the first-run backfill window offered by the CLI to
// one week (mirrors scheduler.maxBackfillWindow).
const maxAccountBackfill = 7 * 24 * time.Hour

func newAccountCmd(dbPath *string) *cobra.Command {
	accountCmd := &cobra.Command{
		Use:   "account",
		Short: "Manage email accounts",
	}
	accountCmd.AddCommand(
		newAccountListCmd(dbPath),
		newAccountAddCmd(dbPath),
		newAccountEditCmd(dbPath),
		newAccountRemoveCmd(dbPath),
		newAccountToggleCmd(dbPath, true),
		newAccountToggleCmd(dbPath, false),
		newAccountResetSyncCmd(dbPath),
	)
	return accountCmd
}

func newAccountListCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured accounts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withDB(cmd.Context(), resolveDBPath(*dbPath), func(ctx context.Context, sqlDB *sql.DB) error {
				return runAccountList(ctx, repo.NewAccountRepo(sqlDB))
			})
		},
	}
}

func newAccountAddCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "add",
		Short: "Add a new email account",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAccountAdd(cmd.Context(), resolveDBPath(*dbPath))
		},
	}
}

func newAccountEditCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "edit <email|name>",
		Short: "Reconfigure an existing account",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd.Context(), resolveDBPath(*dbPath), func(ctx context.Context, sqlDB *sql.DB) error {
				ar := repo.NewAccountRepo(sqlDB)
				acc, err := ar.Get(ctx, args[0])
				if err != nil {
					return err
				}
				if acc == nil {
					return fmt.Errorf("no account matching %q", args[0])
				}
				sr := repo.NewSettingsRepo(sqlDB)
				return addOrEditAccount(ctx, bufio.NewScanner(os.Stdin), ar, sr,
					repo.NewClauseRepo(sqlDB), repo.NewRuleRepo(sqlDB), acc)
			})
		},
	}
}

func newAccountRemoveCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <email|name>",
		Short: "Remove an account",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd.Context(), resolveDBPath(*dbPath), func(ctx context.Context, sqlDB *sql.DB) error {
				return runAccountRemove(ctx, repo.NewAccountRepo(sqlDB), args[0])
			})
		},
	}
}

func newAccountResetSyncCmd(dbPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "reset-sync <email|name>",
		Short: "Forget where polling left off, so the next poll backfills again",
		Long: "Deletes the account's sync state. The next poll is then treated as a first run: " +
			"it processes unread mail within the account's backfill window and re-establishes " +
			"the baseline.\n\n" +
			"Changing the backfill window alone does nothing on an account that has already " +
			"polled, because the window is only consulted on a first run.\n\n" +
			"Mail already stored is not notified a second time.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd.Context(), resolveDBPath(*dbPath), func(ctx context.Context, sqlDB *sql.DB) error {
				return runAccountResetSync(ctx, repo.NewAccountRepo(sqlDB), repo.NewSyncStateRepo(sqlDB), args[0])
			})
		},
	}
}

func runAccountResetSync(
	ctx context.Context, ar *repo.AccountRepo, sr *repo.SyncStateRepo, ref string,
) error {
	acc, err := ar.Get(ctx, ref)
	if err != nil {
		return err
	}
	if acc == nil {
		return fmt.Errorf("no account matching %q", ref)
	}
	if err := sr.Delete(ctx, acc.ID); err != nil {
		return err
	}
	if acc.BackfillWindow <= 0 {
		// Without a window the next poll re-baselines and processes nothing, which
		// is unlikely to be what the caller wanted.
		fmt.Printf("Reset sync state for %s. Backfill is off, so the next poll will "+
			"only re-establish the baseline — set a window with 'account edit %s'.\n",
			acc.Email, acc.Email)
		return nil
	}
	fmt.Printf("Reset sync state for %s. The next poll will process unread mail from the "+
		"last %s. Restart the daemon to poll now.\n", acc.Email, acc.BackfillWindow)
	return nil
}

func newAccountToggleCmd(dbPath *string, enable bool) *cobra.Command {
	use, short := "disable <email|name>", "Stop polling an account"
	if enable {
		use, short = "enable <email|name>", "Resume polling an account"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd.Context(), resolveDBPath(*dbPath), func(ctx context.Context, sqlDB *sql.DB) error {
				ar := repo.NewAccountRepo(sqlDB)
				acc, err := ar.Get(ctx, args[0])
				if err != nil {
					return err
				}
				if acc == nil {
					return fmt.Errorf("no account matching %q", args[0])
				}
				if err := ar.SetEnabled(ctx, acc.ID, enable); err != nil {
					return err
				}
				state := "disabled"
				if enable {
					state = "enabled"
				}
				fmt.Printf("Account %s %s.\n", acc.Email, state)
				return nil
			})
		},
	}
}

func runAccountList(ctx context.Context, ar *repo.AccountRepo) error {
	accounts, err := ar.List(ctx)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		fmt.Println("No accounts configured. Add one with: email-agent account add")
		return nil
	}

	fmt.Printf("%-20s  %-28s  %-24s  %-7s  %-8s  %-6s  %-5s  %s\n",
		"NAME", "EMAIL", "HOST", "ENABLED", "AUTH", "DIGEST", "FOCUS", "CHAT")
	fmt.Printf("%-20s  %-28s  %-24s  %-7s  %-8s  %-6s  %-5s  %s\n",
		strings.Repeat("-", 20), strings.Repeat("-", 28), strings.Repeat("-", 24),
		"-------", "--------", "------", "-----", "----")
	for _, a := range accounts {
		digest, focus, chat := "on", "-", "main"
		if !a.DigestEnabled {
			digest = "off"
		}
		if a.Focus != "" {
			focus = "yes"
		}
		if a.TelegramChatID != 0 {
			chat = strconv.FormatInt(a.TelegramChatID, 10)
		}
		fmt.Printf("%-20s  %-28s  %-24s  %-7v  %-8s  %-6s  %-5s  %s\n",
			a.Name, a.Email, a.Host, a.Enabled, a.AuthType, digest, focus, chat)
	}
	return nil
}

func runAccountAdd(ctx context.Context, path string) error {
	return withDB(ctx, path, func(ctx context.Context, sqlDB *sql.DB) error {
		return addOrEditAccount(ctx, bufio.NewScanner(os.Stdin),
			repo.NewAccountRepo(sqlDB), repo.NewSettingsRepo(sqlDB),
			repo.NewClauseRepo(sqlDB), repo.NewRuleRepo(sqlDB), nil)
	})
}

func runAccountRemove(ctx context.Context, ar *repo.AccountRepo, ref string) error {
	acc, err := ar.Get(ctx, ref)
	if err != nil {
		return err
	}
	if acc == nil {
		return fmt.Errorf("no account matching %q", ref)
	}

	sc := bufio.NewScanner(os.Stdin)
	if !confirm(sc, fmt.Sprintf("Remove account %s?", acc.Email), false) {
		fmt.Println("Cancelled.")
		return nil
	}
	if confirm(sc, "Also delete everything stored for it (emails, classifications, digests, "+
		"learned senders, rules and clauses, sync state)?", false) {
		if err := ar.PurgeData(ctx, acc.ID); err != nil {
			return err
		}
		fmt.Println("Deleted the account's stored data.")
	}
	if err := ar.Delete(ctx, acc.ID); err != nil {
		return err
	}
	fmt.Printf("Removed account %s.\n", acc.Email)
	return nil
}

// addOrEditAccount prompts for account fields and upserts the result. When
// existing is non-nil the prompts are pre-filled with its values (edit flow);
// the account identity (id) always tracks the email address.
func addOrEditAccount(
	ctx context.Context, sc *bufio.Scanner, ar *repo.AccountRepo, sr *repo.SettingsRepo,
	cr *repo.ClauseRepo, rr *repo.RuleRepo, existing *domain.Account,
) error {
	cur := domain.Account{
		Port:         993,
		TLS:          true,
		PollInterval: defaultPollInterval(ctx, sr),
		// A password is the default: with an app password Gmail needs no Google
		// Cloud project, no consent screen and no weekly re-authorisation. OAuth
		// stays for Workspace domains where an admin has switched passwords off.
		AuthType: domain.AuthPassword,
		Enabled:  true,
		// The zero value would silently switch the digest off for every new
		// account; on is the behaviour every account had before the setting
		// existed.
		DigestEnabled: true,
	}
	if existing != nil {
		cur = *existing
	}

	fmt.Println("Email Account")
	authType := strings.ToLower(promptText(sc, "  Auth type (password/oauth)", cur.AuthType))
	if authType != domain.AuthPassword && authType != domain.AuthOAuth {
		return fmt.Errorf("auth type must be %q or %q", domain.AuthPassword, domain.AuthOAuth)
	}
	if authType == domain.AuthOAuth && !oauthClientConfigured(ctx, sr) {
		// Consent runs before the account is persisted, so without a Google
		// client the whole wizard would fail after every other question. Stop
		// here instead, while nothing has been typed yet.
		return fmt.Errorf("oauth accounts need a Google client first: run 'email-agent init oauth'")
	}

	// Email identifies the account, so ask it first; other fields default from it.
	email := promptText(sc, "  Email", cur.Email)

	name := cur.Name
	if name == "" {
		name = email
	}
	host, username := cur.Host, cur.Username
	port, tls := cur.Port, cur.TLS

	if authType == domain.AuthOAuth {
		// Gmail OAuth has well-known IMAP settings — no need to prompt for them.
		if host == "" {
			host = "imap.gmail.com"
		}
		if username == "" {
			username = email
		}
	} else if preset, ok := knownProvider(email); ok && host == "" {
		// A provider with well-known IMAP settings: a new account needs only the
		// address and the password. Everything set here stays editable later
		// through `account edit`, which asks the full set for an existing host.
		host, port, tls, username = preset.host, preset.port, true, email
		fmt.Printf("  %s detected: %s:%d, TLS\n", preset.name, host, port)
		if preset.hint != "" {
			fmt.Println("  " + preset.hint)
		}
	} else {
		// Password IMAP (any provider): ask the connection details.
		name = promptText(sc, "  Name", name)
		host = promptText(sc, "  Host", host)
		p, perr := promptInt(sc, "  Port", port)
		if perr != nil {
			return perr
		}
		port = p
		if username == "" {
			username = email
		}
		username = promptText(sc, "  Username", username)
		tls = promptText(sc, "  TLS", strconv.FormatBool(tls)) == "true"
	}

	poll, err := promptDuration(sc, "  Poll interval (bare number = minutes)", cur.PollInterval, "m")
	if err != nil {
		return err
	}
	if poll <= 0 {
		// The daemon refuses to start on a non-positive poll interval, so catch
		// it here rather than persisting a config that breaks at startup.
		return fmt.Errorf("poll interval must be positive, got %s", poll)
	}

	backfill, err := promptDuration(sc,
		"  First-run backfill of unread mail (0 = off, max 168h; bare number = hours)",
		cur.BackfillWindow, "h")
	if err != nil {
		return err
	}
	if backfill < 0 {
		backfill = 0
	}
	if backfill > maxAccountBackfill {
		backfill = maxAccountBackfill
		fmt.Printf("  (clamped to the %s maximum)\n", maxAccountBackfill)
	}

	// Focus mode. Explained inline because the setting is only useful when
	// phrased well, and an operator sees this prompt once per account.
	fmt.Println("  Focus: what you want to hear about from this mailbox, in your own words.")
	fmt.Println("    Empty = everything is judged on its own merits.")
	fmt.Println("    Example: only mail addressed to me directly, or tickets and documents")
	fmt.Println("             where someone mentions me, assigns me or asks for my review")
	focus := strings.TrimSpace(promptText(sc, "  Focus", cur.Focus))
	aliases, bots := cur.Aliases, cur.BotHandles
	if focus != "" {
		fmt.Println("  Names you are addressed by, comma-separated (first name, Jira handle, @mention).")
		fmt.Println("    Lets the classifier spot a mention of you inside a notification.")
		aliases = splitCSV(promptText(sc, "  Aliases", strings.Join(cur.Aliases, ", ")))
		fmt.Println("  Automation accounts, comma-separated (an AI code reviewer, a dependency bot).")
		fmt.Println("    Their comments on your threads are dropped; a person's are delivered.")
		fmt.Println("    GitHub Apps ending in [bot] are recognised without being listed.")
		bots = splitCSV(promptText(sc, "  Bot handles", strings.Join(cur.BotHandles, ", ")))
	}
	digestEnabled := confirm(sc, "  Send a daily digest for this account?", cur.DigestEnabled)
	chatID, err := promptAccountChat(ctx, sc, sr, cur.TelegramChatID)
	if err != nil {
		return err
	}

	acc := domain.Account{
		ID:             email, // identity = email
		Name:           name,
		Email:          email,
		Host:           host,
		Port:           port,
		Username:       username,
		TLS:            tls,
		PollInterval:   poll,
		AuthType:       authType,
		Enabled:        cur.Enabled,
		DigestTime:     cur.DigestTime,
		BackfillWindow: backfill,
		Focus:          focus,
		Aliases:        aliases,
		BotHandles:     bots,
		DigestEnabled:  digestEnabled,
		TelegramChatID: chatID,
	}

	if acc.Email == "" || acc.Host == "" {
		return fmt.Errorf("email and host are required")
	}

	if authType == domain.AuthOAuth {
		if err := configureAccountOAuth(ctx, sc, sr, &cur, &acc); err != nil {
			return err
		}
	} else {
		password, perr := promptPassword("  Password (Enter to keep unchanged)", sc)
		if perr != nil {
			return fmt.Errorf("read password: %w", perr)
		}
		acc.Password = cur.Password
		if password != "" {
			acc.Password = password
		}
		if acc.Password == "" {
			return fmt.Errorf("password is required")
		}
	}

	if err := ar.Upsert(ctx, acc); err != nil {
		return err
	}
	fmt.Printf("\nSaved account %s.\n", acc.Email)

	// Seed default rules/clauses for newly added accounts only.
	if existing == nil {
		if err := seedAccountDefaults(ctx, sc, sr, cr, rr, acc.ID); err != nil {
			return fmt.Errorf("seed defaults: %w", err)
		}
	}
	return nil
}

// providerPreset is the IMAP endpoint of a mail provider whose settings every
// client hard-codes, so a newcomer is not asked for them.
type providerPreset struct {
	name string
	host string
	port int
	// hint tells the user what kind of password the provider expects, where
	// the account password will not work.
	hint string
}

const gmailHint = "Gmail needs an app password (2-Step Verification must be on): " +
	"https://myaccount.google.com/apppasswords"

// knownProviders maps address domains onto presets. Only providers whose IMAP
// endpoint is fixed and documented; anything else is asked for.
var knownProviders = map[string]providerPreset{
	"gmail.com":      {name: "Gmail", host: "imap.gmail.com", port: 993, hint: gmailHint},
	"googlemail.com": {name: "Gmail", host: "imap.gmail.com", port: 993, hint: gmailHint},
	"outlook.com":    {name: "Outlook", host: "outlook.office365.com", port: 993},
	"hotmail.com":    {name: "Outlook", host: "outlook.office365.com", port: 993},
	"live.com":       {name: "Outlook", host: "outlook.office365.com", port: 993},
	"icloud.com": {name: "iCloud", host: "imap.mail.me.com", port: 993,
		hint: "iCloud needs an app-specific password: https://account.apple.com"},
	"me.com": {name: "iCloud", host: "imap.mail.me.com", port: 993},
	"yandex.ru": {name: "Yandex", host: "imap.yandex.ru", port: 993,
		hint: "Yandex needs an app password: https://id.yandex.ru/security/app-passwords"},
	"yandex.com":   {name: "Yandex", host: "imap.yandex.ru", port: 993},
	"fastmail.com": {name: "Fastmail", host: "imap.fastmail.com", port: 993},
}

// knownProvider looks an address's domain up in knownProviders.
func knownProvider(email string) (providerPreset, bool) {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return providerPreset{}, false
	}
	preset, ok := knownProviders[strings.ToLower(strings.TrimSpace(email[at+1:]))]
	return preset, ok
}

// promptAccountChat asks which Telegram chat this account notifies. Enter keeps
// the installation's main chat — the right answer for the owner's own
// mailboxes. "detect" waits for the account's person to message the bot and
// takes their chat, the way init does for the main chat; a chat id can also be
// typed. Only that chat will then receive, and be able to act on, this
// account's mail.
func promptAccountChat(ctx context.Context, sc *bufio.Scanner, sr *repo.SettingsRepo, current int64) (int64, error) {
	fmt.Println("  Telegram chat for this account: Enter = your main chat; a chat id;")
	fmt.Println("    or 'detect' — have that person message the bot now (most recent message wins).")
	def := "main"
	if current != 0 {
		def = strconv.FormatInt(current, 10)
	}
	answer := strings.ToLower(strings.TrimSpace(promptText(sc, "  Telegram chat", def)))
	switch answer {
	case "", "main":
		return 0, nil
	case "detect":
		token, err := sr.Get(ctx, config.KeyTelegramBotToken)
		if err != nil {
			return 0, fmt.Errorf("read bot token: %w", err)
		}
		answer = strings.TrimSpace(detectTelegramChatID(token, sc, ""))
	}
	id, err := strconv.ParseInt(answer, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("telegram chat must be 'main', 'detect' or a chat id, got %q", answer)
	}
	return id, nil
}

// splitCSV parses a comma-separated answer, dropping blanks so a trailing comma
// cannot yield an empty alias that would match every message.
func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// oauthClientConfigured reports whether a Google OAuth client (client id +
// secret) has been configured, which is the signal to default new accounts to
// oauth instead of password.
func oauthClientConfigured(ctx context.Context, sr *repo.SettingsRepo) bool {
	all, err := sr.GetAll(ctx)
	if err != nil {
		return false
	}
	return all[config.KeyOAuthGoogleClientID] != "" && all[config.KeyOAuthGoogleClientSecret] != ""
}

// seedAccountDefaults seeds the Set A default ignore clauses (when an LLM provider
// is configured) and offers the Set B example rules. Idempotent: clauses are only
// seeded when the account has none yet.
func seedAccountDefaults(
	ctx context.Context, sc *bufio.Scanner,
	sr *repo.SettingsRepo, cr *repo.ClauseRepo, rr *repo.RuleRepo, accountID string,
) error {
	provider, err := sr.Get(ctx, config.KeyLLMProvider)
	if err != nil {
		return err
	}
	if provider != "" {
		seeded, err := seedDefaultClausesIfEmpty(ctx, cr, accountID)
		if err != nil {
			return err
		}
		if seeded {
			fmt.Printf("Seeded %d default ignore clauses (manage with 'clauses').\n",
				len(filter.DefaultIgnoreClauses()))
		}
	}

	examples := filter.ExampleRules()
	fmt.Println("\nExample filter rules (edit/enable later with 'rules'):")
	for _, r := range examples {
		fmt.Printf("  - ignore %s %q\n", r.Type, r.Value)
	}
	enable := confirm(sc, "Add these example rules (enabled)?", false)
	for _, r := range examples {
		r.ID = idx.GenerateID()
		r.AccountID = accountID
		r.Source = domain.RuleSourceDefault
		r.Enabled = enable
		if err := rr.Add(ctx, r); err != nil {
			return err
		}
	}
	if enable {
		fmt.Println("Example rules added (enabled).")
	} else {
		fmt.Println("Example rules added (disabled).")
	}
	return nil
}

// seedDefaultClausesIfEmpty inserts the Set A default ignore clauses for an
// account that has none yet. Returns whether it seeded. Shared by account
// creation and the post-LLM-config reconciliation in init.
func seedDefaultClausesIfEmpty(ctx context.Context, cr *repo.ClauseRepo, accountID string) (bool, error) {
	count, err := cr.Count(ctx, accountID)
	if err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}
	for _, text := range filter.DefaultIgnoreClauses() {
		if err := cr.Add(ctx, domain.LLMClause{
			ID:        idx.GenerateID(),
			AccountID: accountID,
			Text:      text,
			Enabled:   true,
			Source:    domain.RuleSourceDefault,
		}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// reconcileDefaultClauses seeds default ignore clauses for every account that has
// none, provided an LLM provider is configured. Called after the LLM section of
// init so accounts created before the LLM was enabled still get the defaults
// (replacing the old migration-time backfill).
func reconcileDefaultClauses(ctx context.Context, sqlDB *sql.DB) error {
	sr := repo.NewSettingsRepo(sqlDB)
	provider, err := sr.Get(ctx, config.KeyLLMProvider)
	if err != nil || provider == "" {
		return err
	}
	ar := repo.NewAccountRepo(sqlDB)
	cr := repo.NewClauseRepo(sqlDB)
	accounts, err := ar.List(ctx)
	if err != nil {
		return err
	}
	seeded := 0
	for _, a := range accounts {
		ok, err := seedDefaultClausesIfEmpty(ctx, cr, a.ID)
		if err != nil {
			return err
		}
		if ok {
			seeded++
		}
	}
	if seeded > 0 {
		fmt.Printf("Seeded default ignore clauses for %d account(s).\n", seeded)
	}
	return nil
}

// defaultPollInterval returns the global poll.default_interval setting, falling
// back to config.DefaultPollInterval when unset, invalid, or unreadable.
func defaultPollInterval(ctx context.Context, sr *repo.SettingsRepo) time.Duration {
	v, err := sr.Get(ctx, config.KeyPollDefaultInterval)
	if err != nil {
		return config.DefaultPollInterval
	}
	return config.PollIntervalOrDefault(v)
}

// configureAccountOAuth carries over existing tokens and runs the Google consent
// flow when needed, populating acc's OAuth fields.
func configureAccountOAuth(
	ctx context.Context, sc *bufio.Scanner, sr *repo.SettingsRepo, cur, acc *domain.Account,
) error {
	acc.OAuthRefreshToken = cur.OAuthRefreshToken
	acc.OAuthAccessToken = cur.OAuthAccessToken
	acc.OAuthTokenExpiry = cur.OAuthTokenExpiry

	needConsent := acc.OAuthRefreshToken == ""
	if !needConsent {
		needConsent = confirm(sc, "  Re-authorize with Google now?", false)
	}
	if needConsent {
		toks, err := runOAuthConsent(ctx, sr)
		if err != nil {
			return err
		}
		acc.OAuthRefreshToken = toks.RefreshToken
		acc.OAuthAccessToken = toks.AccessToken
		acc.OAuthTokenExpiry = toks.Expiry
	}
	if acc.OAuthRefreshToken == "" {
		return fmt.Errorf("OAuth authorization is required for an oauth account")
	}
	return nil
}

// runOAuthConsent loads the global Google client credentials and runs the
// browser consent flow.
func runOAuthConsent(ctx context.Context, sr *repo.SettingsRepo) (oauth.Tokens, error) {
	all, err := sr.GetAll(ctx)
	if err != nil {
		return oauth.Tokens{}, err
	}
	id := all[config.KeyOAuthGoogleClientID]
	secret := all[config.KeyOAuthGoogleClientSecret]
	if id == "" || secret == "" {
		return oauth.Tokens{}, fmt.Errorf(
			"no Google OAuth client configured — run 'email-agent init oauth' first")
	}
	return oauth.Consent(ctx, oauth.GoogleConfig(id, secret))
}

// withDB opens the (existing) database, runs migrations, and invokes fn.
func withDB(ctx context.Context, path string, fn func(context.Context, *sql.DB) error) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("database not found at %s — run 'email-agent init' first", path)
	}
	hexKey, err := keychain.Load()
	if err != nil {
		return err
	}
	sqlDB, err := db.Open(path, hexKey)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer sqlDB.Close() //nolint:errcheck
	if err := db.Migrate(ctx, sqlDB); err != nil {
		return err
	}
	return fn(ctx, sqlDB)
}

func promptInt(sc *bufio.Scanner, label string, def int) (int, error) {
	v := promptText(sc, label, strconv.Itoa(def))
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid number %q", strings.TrimSpace(label), v)
	}
	return n, nil
}

// promptDuration reads a duration, accepting a plain number as shorthand for
// unitSuffix — "48" with "h" reads as "48h". Go's ParseDuration rejects
// unitless input, which is an easy mistake to make at an interactive prompt.
func promptDuration(sc *bufio.Scanner, label string, def time.Duration, unitSuffix string) (time.Duration, error) {
	v := promptText(sc, label, def.String())
	d, err := parseDurationDefaultUnit(v, unitSuffix)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q", strings.TrimSpace(label), v)
	}
	return d, nil
}

// bareNumber matches an unsigned decimal with no unit, the only shape
// parseDurationDefaultUnit completes with a default unit.
var bareNumber = regexp.MustCompile(`^\d+(\.\d+)?$`)

// parseDurationDefaultUnit parses a Go duration string, appending unitSuffix to
// a bare number. Everything else, including overflow, sign and format handling,
// stays with the standard parser — so "NaN", "Inf" and "-5" remain errors.
func parseDurationDefaultUnit(s, unitSuffix string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if bareNumber.MatchString(s) {
		s += unitSuffix
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("parse duration %q: %w", s, err)
	}
	return d, nil
}

func confirm(sc *bufio.Scanner, question string, def bool) bool {
	d := "n"
	if def {
		d = "y"
	}
	answer := promptText(sc, question, d)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}
