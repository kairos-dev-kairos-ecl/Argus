package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/term"
)

var usersCmd = &cobra.Command{
	Use:   "users",
	Short: "Manage users (list, create, reset-password, reset-mfa)",
	Long: `View, create and repair Argus user accounts.

These commands work directly on the database of the server, which they find as the
server does: database.postgres.dsn in the configuration file, or
ARGUS_DATABASE_POSTGRES_DSN. Whoever can read that setting can use them; they ask
for no login, and the audit log names "cli" as the actor.`,
	PersistentPreRun: func(cmd *cobra.Command, _ []string) {
		// An error from here on is not about the arguments, and main prints it
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
	},
}

var usersListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all users",
	Args:  cobra.NoArgs,
	RunE:  withAccounts(listUsers),
}

var usersCreateCmd = &cobra.Command{
	Use:   "create <email> <name>",
	Short: "Create a new user",
	Long:  "Create a new user. " + aboutPasswords,
	Args:  cobra.ExactArgs(2),
	RunE:  withAccounts(createUserAccount),
}

var usersResetPasswordCmd = &cobra.Command{
	Use:   "reset-password <email>",
	Short: "Set a new password for a user",
	Long: `Set a new password for a user, sign them out everywhere, and unlock the account if
wrong passwords locked it. Their API keys keep working: revoke those in the dashboard if
somebody else may have them. ` + aboutPasswords,
	Args: cobra.ExactArgs(1),
	RunE: withAccounts(resetPassword),
}

var usersResetMFACmd = &cobra.Command{
	Use:   "reset-mfa <email>",
	Short: "Remove the second factor of a user",
	Long: `Remove the second factor of a user who lost it, with the backup codes, and sign them
out everywhere. They can then sign in with the password alone, and enrol again.`,
	Args: cobra.ExactArgs(1),
	RunE: withAccounts(resetMFA),
}

const aboutPasswords = `The password is asked for twice, or read from standard
input with --password-stdin. It cannot be an argument, because other users of this
machine could see it.`

func init() {
	rootCmd.AddCommand(usersCmd)
	usersCmd.AddCommand(usersListCmd, usersCreateCmd, usersResetPasswordCmd, usersResetMFACmd)

	usersCreateCmd.Flags().StringP("role", "r", auth.RoleAnalyst, "User role (admin, analyst, viewer)")
	for _, cmd := range []*cobra.Command{usersCreateCmd, usersResetPasswordCmd} {
		cmd.Flags().Bool("password-stdin", false, "Read the password from standard input")
	}
}

// accounts is what the commands work with.
type accounts struct {
	store *auth.PgUserStore
	users *auth.UserService
	mfa   *auth.MFAService
	log   *auth.AuditLogger
}

// withAccounts returns a RunE that connects to the database for run.
func withAccounts(run func(cmd *cobra.Command, a *accounts, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		log, err := newLogger(viper.GetBool("logging.dev"))
		if err != nil {
			return fmt.Errorf("failed to create logger: %w", err)
		}
		defer func() { _ = log.Sync() }()
		var breached auth.BreachChecker
		if cmd.Flags().Lookup("password-stdin") != nil { // the others set no password
			if breached, err = newBreachChecker(log); err != nil {
				return err
			}
		}
		pool, err := openUserDatabase(cmd.Context())
		if err != nil {
			return err
		}
		defer pool.Close()

		a := &accounts{store: auth.NewPgUserStore(pool), log: auth.NewAuditLogger(auth.NewPgAuditStore(pool))}
		a.users = auth.NewUserService(a.store, breached)
		// Reset neither encrypts nor decrypts. The key of the server is not loaded,
		// because that creates one if it is missing.
		unused := make([]byte, 32)
		if _, err := rand.Read(unused); err != nil {
			return err
		}
		a.mfa, err = auth.NewMFAService(auth.NewPgMFAStore(pool), a.users, base64.StdEncoding.EncodeToString(unused))
		if err != nil {
			return err
		}
		return run(cmd, a, args)
	}
}

// usersMigration is the last migration that the commands here depend on.
const usersMigration = 24

// openUserDatabase connects to the database of the server. Unlike the server it
// leaves the migrations alone: they can delete data, and an operator who only
// wants to see the users does not expect that.
func openUserDatabase(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := viper.GetString("database.postgres.dsn")
	if dsn == "" {
		return nil, errors.New("database.postgres.dsn (ARGUS_DATABASE_POSTGRES_DSN) is not set. " +
			"It must be the same as for the server")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	// The error can quote the password. The server takes only URLs, see
	// storage.ConnectPostgres.
	if err != nil || (!strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://")) {
		return nil, errors.New("database.postgres.dsn must be a valid postgres:// URL, " +
			"with special characters in the password percent-encoded")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create postgres pool: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("cannot reach postgres: %w", err)
	}
	if err := checkUserSchema(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func checkUserSchema(ctx context.Context, pool *pgxpool.Pool) error {
	var version int
	var dirty bool
	err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty)
	var pgErr *pgconn.PgError
	noTable := errors.As(err, &pgErr) && pgErr.Code == "42P01"
	switch {
	case noTable || errors.Is(err, pgx.ErrNoRows):
		return errors.New("this database has no Argus tables yet: check that the DSN is right, " +
			"and start the server once to create them")
	case err != nil:
		return fmt.Errorf("cannot read the state of the database: %w", err)
	case dirty:
		return fmt.Errorf("migration %d of this database failed halfway: the log of the server says why, "+
			"and it has to be repaired first", version)
	case version < usersMigration:
		return fmt.Errorf("this database is from an older version of Argus (migration %d, needs %d): "+
			"start the server of this version once to update it", version, usersMigration)
	}
	return nil
}

// maxListed is the most users that UserStore.ListUsers returns.
const maxListed = 1000

func listUsers(cmd *cobra.Command, a *accounts, _ []string) error {
	users, err := a.store.ListUsers(cmd.Context(), nil)
	if err != nil {
		return err
	}
	table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tEMAIL\tNAME\tROLE\tSTATUS\tMFA\tLAST LOGIN")
	for _, u := range users {
		status, mfa, login := u.Status, "off", "never"
		if u.LockedUntil != nil && u.LockedUntil.After(time.Now()) {
			status += ", locked"
		}
		if u.MFAEnabled {
			mfa = "on"
		}
		if u.LastLoginAt != nil {
			login = u.LastLoginAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			u.ID, printable(u.Email), printable(u.DisplayName), printable(u.Role), printable(status), mfa, login)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if len(users) >= maxListed {
		fmt.Fprintf(cmd.ErrOrStderr(), "Only the %d newest users are listed.\n", maxListed)
	}
	return nil
}

// printable escapes what could change the terminal or pass for something else,
// such as control characters and those that reverse the direction of writing.
func printable(s string) string {
	quoted := strconv.Quote(s)
	return quoted[1 : len(quoted)-1]
}

func createUserAccount(cmd *cobra.Command, a *accounts, args []string) error {
	email, name := args[0], args[1]
	role, _ := cmd.Flags().GetString("role")
	// Also catches the arguments in the wrong order
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email {
		return fmt.Errorf("%q is not an email address", email)
	}
	// Any user ends the setup in the browser, see SetupManager.IsSetupRequired
	if role != auth.RoleAdmin {
		users, err := a.store.ListUsers(cmd.Context(), nil)
		if err != nil {
			return err
		}
		if len(users) == 0 {
			return errors.New("the first user must be an admin; use --role admin, or finish setup in the browser")
		}
	}

	password, err := readNewPassword(cmd)
	if err != nil {
		return err
	}
	holdInterrupts(cmd)
	user, err := a.users.CreateUser(cmd.Context(), email, name, password, role, nil)
	if err != nil {
		return err
	}
	auditErr := a.audit(cmd, auth.ActionUserCreate, user)
	fmt.Fprintf(cmd.OutOrStdout(), "Created %s with the role %s.\n", printable(user.Email), user.Role)
	return auditErr
}

// stillAccepted is about auth.SessionCacheTTL. The server is not told of a change
// that is made here.
var stillAccepted = fmt.Sprintf("A running server can go on accepting an open one for up to %.0f seconds.",
	auth.SessionCacheTTL.Seconds())

func resetPassword(cmd *cobra.Command, a *accounts, args []string) error {
	user, err := a.find(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	password, err := readNewPassword(cmd)
	if err != nil {
		return err
	}
	holdInterrupts(cmd)
	if err := a.users.ResetPassword(cmd.Context(), user.ID, password); err != nil {
		return err
	}
	// Even if the rest fails, the password was changed
	auditErr := a.audit(cmd, auth.ActionPasswordReset, user)
	unlockErr := a.store.UnlockUser(cmd.Context(), user.ID)
	if unlockErr != nil {
		unlockErr = fmt.Errorf("the account may still be locked by wrong passwords: %w", unlockErr)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Set a new password for %s and ended their sessions. %s\n",
		printable(user.Email), stillAccepted)
	a.noteInactive(cmd, user)
	return errors.Join(unlockErr, auditErr)
}

func resetMFA(cmd *cobra.Command, a *accounts, args []string) error {
	user, err := a.find(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	holdInterrupts(cmd)
	if err := a.mfa.Reset(cmd.Context(), user.ID); err != nil {
		return err
	}
	auditErr := a.audit(cmd, auth.ActionMFAReset, user)
	fmt.Fprintf(cmd.OutOrStdout(), "Removed the second factor of %s and ended their sessions. %s\n",
		printable(user.Email), stillAccepted)
	a.noteInactive(cmd, user)
	return auditErr
}

// stopSignals are what ends a command early: Ctrl-C, kill, and closing the terminal.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// holdInterrupts lets the command finish, so that no change is made without its
// audit entry. What is left to do has time limits. signal.Ignore would not do: on
// Windows the process ends all the same.
//
// Print only after audit all the same, so that success is not reported too early.
func holdInterrupts(cmd *cobra.Command) {
	// Printing sends this if nobody reads the output, as with "| true"
	signal.Ignore(syscall.SIGPIPE)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, stopSignals...)
	go func() {
		for range stop {
			fmt.Fprintln(cmd.ErrOrStderr(), "finishing, please wait")
		}
	}()
}

// find returns the user with this email address, in any letter case.
func (a *accounts) find(ctx context.Context, email string) (*auth.User, error) {
	user, err := a.store.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, fmt.Errorf("there is no user with the email address %q", email)
	}
	return user, nil
}

func (a *accounts) noteInactive(cmd *cobra.Command, user *auth.User) {
	if user.Status != auth.StatusActive {
		fmt.Fprintf(cmd.ErrOrStderr(), "Note: the account is %s, so they still cannot sign in.\n", printable(user.Status))
	}
}

// audit records what was done to user. Nobody is signed in here, so the entry has
// no user ID of an actor.
func (a *accounts) audit(cmd *cobra.Command, action string, user *auth.User) error {
	err := a.log.LogAction(cmd.Context(), action, "user", map[string]any{
		"actor": "cli", "user_id": user.ID.String(), "email": user.Email})
	if err != nil {
		return fmt.Errorf("the change was made, but is missing in the audit log: %w", err)
	}
	return nil
}

// readNewPassword gets a password from the terminal, or from standard input if
// the flag says so. The rules for passwords are checked when it is set.
func readNewPassword(cmd *cobra.Command) (string, error) {
	fromStdin, err := cmd.Flags().GetBool("password-stdin")
	if err != nil {
		return "", err
	}
	in := cmd.InOrStdin()
	file, _ := in.(*os.File)
	terminal := file != nil && term.IsTerminal(int(file.Fd()))
	switch {
	case fromStdin && terminal:
		return "", errors.New("--password-stdin is for a pipe or a file, a terminal would show the password: " +
			"leave it out to be asked")
	case fromStdin:
		return passwordFrom(in)
	case !terminal:
		return "", errors.New("standard input is not a terminal, so the password cannot be asked for: " +
			"use --password-stdin")
	}
	return askTwice(func(prompt string) (string, error) {
		fmt.Fprint(cmd.ErrOrStderr(), prompt)
		defer fmt.Fprintln(cmd.ErrOrStderr())
		return readHidden(int(file.Fd()))
	})
}

// readHidden reads a line without showing it. If a signal ends the wait, it turns
// the echo back on, which term.ReadPassword does not, and returns an error.
func readHidden(fd int) (string, error) {
	before, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, stopSignals...)
	defer signal.Stop(stop)

	type line struct {
		password []byte
		err      error
	}
	read := make(chan line, 1)
	go func() {
		password, err := term.ReadPassword(fd)
		read <- line{password, err}
	}()
	select {
	case l := <-read:
		return string(l.password), l.err
	case <-stop: // the read goes on until the program ends, which is now
		return "", errors.Join(errors.New("interrupted"), term.Restore(fd, before))
	}
}

func askTwice(ask func(prompt string) (string, error)) (string, error) {
	var typed [2]string
	for i, prompt := range []string{"New password: ", "Repeat the password: "} {
		var err error
		if typed[i], err = ask(prompt); err != nil {
			return "", fmt.Errorf("failed to read the password: %w", err)
		}
	}
	if typed[0] != typed[1] {
		return "", errors.New("the passwords do not match")
	}
	return typed[0], nil
}

// passwordFrom reads a password that is all of in, but for one line end.
func passwordFrom(in io.Reader) (string, error) {
	// Far more than a password can have, so a longer one is still refused
	content, err := io.ReadAll(io.LimitReader(in, 64<<10))
	if err != nil {
		return "", fmt.Errorf("failed to read the password: %w", err)
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(content), "\n"), "\r")
	if password == "" {
		return "", errors.New("the password on standard input is empty")
	}
	// Nobody could type the rest at the login. It comes from files with more in
	// them, or in another encoding.
	if !utf8.ValidString(password) || strings.ContainsAny(password, "\r\n\x00\ufeff") {
		return "", errors.New("the password on standard input must be one line of plain UTF-8 text")
	}
	return password, nil
}
