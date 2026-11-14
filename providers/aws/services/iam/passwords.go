package iam

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const (
	maxPassword        = 128
	defaultMinPassword = 8
	minPolicyLength    = 6
	maxPasswordAge     = 1095
	maxReusePrevention = 24
	// Passwords are kept only as salted PBKDF2-SHA256 hashes.
	hashIterations = 100000
	hashLength     = 32
	// passwordSymbols are the symbols IAM password policies count.
	passwordSymbols = "!@#$%^&*()_+-=[]{}|'"
)

var validAlias = regexp.MustCompile(`^[a-z0-9]([a-z0-9]|-[a-z0-9])*$`)

// ---- Password hashes

func hashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)                                                       // crypto/rand never fails on supported platforms.
	key, _ := pbkdf2.Key(sha256.New, password, salt, hashIterations, hashLength) // Valid parameters never fail.
	return "pbkdf2-sha256$" + strconv.Itoa(hashIterations) + "$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key)
}

// passwordMatches checks a password against a hash hashPassword made, in constant time.
func passwordMatches(password, hash string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 {
		return false
	}
	iterations, err1 := strconv.Atoi(parts[1])
	salt, err2 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err3 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || err3 != nil || iterations < 1 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// ---- Password policy

// passwordRules are the account's password policy as it's kept. Unset numbers are zero.
type passwordRules struct {
	MinLength                              int32
	Uppercase, Lowercase, Numbers, Symbols bool
	AllowChange, HardExpiry                bool
	MaxAge, ReusePrevention                int32
}

func (r passwordRules) present() *gen.PasswordPolicy {
	expire := r.MaxAge > 0
	p := &gen.PasswordPolicy{MinimumPasswordLength: &r.MinLength, RequireUppercaseCharacters: &r.Uppercase, RequireLowercaseCharacters: &r.Lowercase,
		RequireNumbers: &r.Numbers, RequireSymbols: &r.Symbols, AllowUsersToChangePassword: &r.AllowChange, ExpirePasswords: &expire, HardExpiry: &r.HardExpiry}
	if r.MaxAge > 0 {
		p.MaxPasswordAge = &r.MaxAge
	}
	if r.ReusePrevention > 0 {
		p.PasswordReusePrevention = &r.ReusePrevention
	}
	return p
}

// passwordRules returns the account's password policy, if it has one.
func (s *Service) passwordRules(ctx context.Context, q querier) (passwordRules, bool, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT password_policy FROM account_settings WHERE account = ? AND password_policy != ''`, account(ctx)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return passwordRules{}, false, nil
	}
	var r passwordRules
	_ = json.Unmarshal([]byte(raw), &r) // Written by this service from the same type.
	return r, err == nil, err
}

// querier is a database or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func violation(message string) error {
	return gen.NewPasswordPolicyViolationExceptionError("Password should " + message + ".")
}

// checkPassword applies the account's password policy, or AWS's default without one: at
// least 8 characters, with three of uppercase, lowercase, numbers and symbols.
func checkPassword(password string, r passwordRules, custom bool) error {
	if len(password) > maxPassword {
		return violation("have at most 128 characters")
	}
	var upper, lower, number, symbol bool
	for _, c := range password {
		switch {
		case unicode.IsUpper(c):
			upper = true
		case unicode.IsLower(c):
			lower = true
		case unicode.IsDigit(c):
			number = true
		case strings.ContainsRune(passwordSymbols, c):
			symbol = true
		}
	}
	if !custom {
		kinds := 0
		for _, has := range []bool{upper, lower, number, symbol} {
			if has {
				kinds++
			}
		}
		if len(password) < defaultMinPassword || kinds < 3 {
			return violation("have at least 8 characters and three of uppercase letters, lowercase letters, numbers and symbols")
		}
		return nil
	}
	switch {
	case len(password) < int(r.MinLength):
		return violation("have at least " + strconv.Itoa(int(r.MinLength)) + " characters")
	case r.Uppercase && !upper:
		return violation("have at least one uppercase letter")
	case r.Lowercase && !lower:
		return violation("have at least one lowercase letter")
	case r.Numbers && !number:
		return violation("have at least one number")
	case r.Symbols && !symbol:
		return violation("have at least one of these symbols: " + passwordSymbols)
	}
	return nil
}

func ensureSettings(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO account_settings (account) VALUES (?)`, account(ctx))
	return err
}

// UpdateAccountPasswordPolicy replaces the account's password policy. Settings left out take
// their defaults, as on AWS.
func (s *Service) UpdateAccountPasswordPolicy(ctx context.Context, in *gen.UpdateAccountPasswordPolicyRequest) (*gen.Unit, error) {
	r := passwordRules{MinLength: defaultMinPassword}
	flag := func(b *bool) bool { return b != nil && *b }
	r.Uppercase, r.Lowercase, r.Numbers, r.Symbols = flag(in.RequireUppercaseCharacters), flag(in.RequireLowercaseCharacters), flag(in.RequireNumbers), flag(in.RequireSymbols)
	r.AllowChange, r.HardExpiry = flag(in.AllowUsersToChangePassword), flag(in.HardExpiry)
	for _, n := range []struct {
		value     *int32
		into      *int32
		low, high int32
		name      string
	}{
		{in.MinimumPasswordLength, &r.MinLength, minPolicyLength, maxPassword, "MinimumPasswordLength"},
		{in.MaxPasswordAge, &r.MaxAge, 1, maxPasswordAge, "MaxPasswordAge"},
		{in.PasswordReusePrevention, &r.ReusePrevention, 1, maxReusePrevention, "PasswordReusePrevention"},
	} {
		if n.value == nil {
			continue
		}
		if *n.value < n.low || *n.value > n.high {
			return nil, invalidInput(n.name + " must be between " + strconv.Itoa(int(n.low)) + " and " + strconv.Itoa(int(n.high)))
		}
		*n.into = *n.value
	}
	data, _ := json.Marshal(r) // Only numbers and booleans.
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := ensureSettings(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE account_settings SET password_policy = ? WHERE account = ?`, string(data), account(ctx))
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

func noPasswordPolicy(ctx context.Context) error {
	return gen.NewNoSuchEntityExceptionError("The Password Policy with domain name " + account(ctx) + " cannot be found.")
}

// GetAccountPasswordPolicy returns the account's password policy.
func (s *Service) GetAccountPasswordPolicy(ctx context.Context, _ *gen.Unit) (*gen.GetAccountPasswordPolicyResponse, error) {
	r, found, err := s.passwordRules(ctx, s.db)
	switch {
	case err != nil:
		return nil, err
	case !found:
		return nil, noPasswordPolicy(ctx)
	}
	return &gen.GetAccountPasswordPolicyResponse{PasswordPolicy: r.present()}, nil
}

// DeleteAccountPasswordPolicy removes the account's password policy, so AWS's default applies.
func (s *Service) DeleteAccountPasswordPolicy(ctx context.Context, _ *gen.Unit) (*gen.Unit, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE account_settings SET password_policy = '' WHERE account = ? AND password_policy != ''`, account(ctx))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, noPasswordPolicy(ctx)
	}
	return &gen.Unit{}, nil
}

// ---- Login profiles

// setPassword checks a new password against the policy and the user's recent passwords, and
// saves it, within a transaction.
func (s *Service) setPassword(ctx context.Context, tx *sql.Tx, user, password string) error {
	r, custom, err := s.passwordRules(ctx, tx)
	if err != nil {
		return err
	}
	if err := checkPassword(password, r, custom); err != nil {
		return err
	}
	if r.ReusePrevention > 0 {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(hash), '[]') FROM (SELECT hash FROM password_history
			WHERE account = ? AND user_name = ? ORDER BY changed DESC, rowid DESC LIMIT ?)`, account(ctx), user, r.ReusePrevention).Scan(&raw); err != nil {
			return err
		}
		var recent []string
		_ = json.Unmarshal([]byte(raw), &recent) // Produced by SQLite from text values.
		for _, h := range recent {
			if passwordMatches(password, h) {
				return violation("not be one of your last " + strconv.Itoa(int(r.ReusePrevention)) + " passwords")
			}
		}
	}
	hash := hashPassword(password)
	if _, err := tx.ExecContext(ctx, `UPDATE login_profiles SET hash = ?, changed = ? WHERE account = ? AND user_name = ?`,
		hash, s.now().Unix(), account(ctx), user); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO password_history (account, user_name, hash, changed) VALUES (?, ?, ?, ?)`, account(ctx), user, hash, s.now().Unix())
	return err
}

func noLoginProfile(user string) error {
	return gen.NewNoSuchEntityExceptionError("Login Profile for User " + user + " cannot be found.")
}

// loginProfile reads a user's login profile.
func (s *Service) loginProfile(ctx context.Context, q querier, user string) (gen.LoginProfile, string, error) {
	var created int64
	var reset bool
	var hash string
	err := q.QueryRowContext(ctx, `SELECT created, reset_required, hash FROM login_profiles WHERE account = ? AND user_name = ?`, account(ctx), user).
		Scan(&created, &reset, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return gen.LoginProfile{}, "", noLoginProfile(user)
	}
	at := time.Unix(created, 0).UTC()
	return gen.LoginProfile{UserName: user, CreateDate: &at, PasswordResetRequired: &reset}, hash, err
}

// CreateLoginProfile gives a user a console password.
func (s *Service) CreateLoginProfile(ctx context.Context, in *gen.CreateLoginProfileRequest) (*gen.CreateLoginProfileResponse, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	reset := in.PasswordResetRequired != nil && *in.PasswordResetRequired
	now := s.now()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO login_profiles (account, user_name, hash, created, changed, reset_required) VALUES (?, ?, '', ?, ?, ?)`,
			account(ctx), u.UserName, now.Unix(), now.Unix(), reset)
		if isUniqueViolation(err) {
			return gen.NewEntityAlreadyExistsExceptionError("Login Profile for user " + u.UserName + " already exists.")
		}
		if err != nil {
			return err
		}
		return s.setPassword(ctx, tx, u.UserName, in.Password)
	})
	if err != nil {
		return nil, err
	}
	return &gen.CreateLoginProfileResponse{LoginProfile: &gen.LoginProfile{UserName: u.UserName, CreateDate: now, PasswordResetRequired: &reset}}, nil
}

// GetLoginProfile reports whether a user has a console password, without the password.
// Without a user name, it describes the calling user.
func (s *Service) GetLoginProfile(ctx context.Context, in *gen.GetLoginProfileRequest) (*gen.GetLoginProfileResponse, error) {
	name := in.UserName
	if name == "" {
		u, err := s.callerUser(ctx)
		if err != nil {
			return nil, err
		}
		name = u.UserName
	} else if _, err := s.user(ctx, name); err != nil {
		return nil, err
	}
	p, _, err := s.loginProfile(ctx, s.db, name)
	if err != nil {
		return nil, err
	}
	return &gen.GetLoginProfileResponse{LoginProfile: &p}, nil
}

// UpdateLoginProfile changes a user's password, or whether they must reset it.
func (s *Service) UpdateLoginProfile(ctx context.Context, in *gen.UpdateLoginProfileRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, _, err := s.loginProfile(ctx, tx, in.UserName); err != nil {
			return err
		}
		if in.PasswordResetRequired != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE login_profiles SET reset_required = ? WHERE account = ? AND user_name = ?`,
				*in.PasswordResetRequired, account(ctx), in.UserName); err != nil {
				return err
			}
		}
		if in.Password == "" {
			return nil
		}
		return s.setPassword(ctx, tx, in.UserName, in.Password)
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteLoginProfile removes a user's console password.
func (s *Service) DeleteLoginProfile(ctx context.Context, in *gen.DeleteLoginProfileRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM login_profiles WHERE account = ? AND user_name = ?`, account(ctx), in.UserName)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
			return noLoginProfile(in.UserName)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM password_history WHERE account = ? AND user_name = ?`, account(ctx), in.UserName)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// callerUser finds the IAM user whose access key signed the request. A caller using the
// account's own credentials isn't an IAM user.
func (s *Service) callerUser(ctx context.Context) (gen.User, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT user_name FROM access_keys WHERE access_key = ? AND account = ?`, kernel.PrincipalFrom(ctx).ID, account(ctx)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return gen.User{}, gen.NewInvalidUserTypeExceptionError("This operation needs an IAM user's credentials, and the request wasn't signed with them.")
	}
	if err != nil {
		return gen.User{}, err
	}
	return s.user(ctx, name)
}

// ChangePassword changes the calling IAM user's own password, given the current one.
func (s *Service) ChangePassword(ctx context.Context, in *gen.ChangePasswordRequest) (*gen.Unit, error) {
	u, err := s.callerUser(ctx)
	if err != nil {
		return nil, err
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		_, hash, err := s.loginProfile(ctx, tx, u.UserName)
		if err != nil {
			return err
		}
		if !passwordMatches(in.OldPassword, hash) {
			return &awserr.Error{Type: "AccessDenied", Status: http.StatusForbidden, Message: "The old password is incorrect."}
		}
		if err := s.setPassword(ctx, tx, u.UserName, in.NewPassword); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE login_profiles SET reset_required = 0 WHERE account = ? AND user_name = ?`, account(ctx), u.UserName)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ---- Account alias

// CreateAccountAlias gives the account an alias, replacing the one it had. Aliases are
// unique across accounts, as on AWS.
func (s *Service) CreateAccountAlias(ctx context.Context, in *gen.CreateAccountAliasRequest) (*gen.Unit, error) {
	if len(in.AccountAlias) < 3 || len(in.AccountAlias) > 63 || !validAlias.MatchString(in.AccountAlias) {
		return nil, invalidInput("An account alias has 3 to 63 lowercase letters, digits and single hyphens, and starts and ends with a letter or digit")
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := ensureSettings(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE account_settings SET alias = ? WHERE account = ?`, in.AccountAlias, account(ctx))
		return err
	})
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("The account alias " + in.AccountAlias + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteAccountAlias removes the account's alias.
func (s *Service) DeleteAccountAlias(ctx context.Context, in *gen.DeleteAccountAliasRequest) (*gen.Unit, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE account_settings SET alias = NULL WHERE account = ? AND alias = ?`, account(ctx), in.AccountAlias)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, gen.NewNoSuchEntityExceptionError("The account alias " + in.AccountAlias + " cannot be found.")
	}
	return &gen.Unit{}, nil
}

// ListAccountAliases lists the account's alias. An account has one at most.
func (s *Service) ListAccountAliases(ctx context.Context, in *gen.ListAccountAliasesRequest) (*gen.ListAccountAliasesResponse, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(alias), '[]') FROM account_settings WHERE account = ? AND alias IS NOT NULL`,
		account(ctx)).Scan(&raw); err != nil {
		return nil, err
	}
	var aliases []string
	_ = json.Unmarshal([]byte(raw), &aliases) // Produced by SQLite from text values.
	items, marker, truncated, err := page(aliases, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListAccountAliasesResponse{AccountAliases: items, Marker: marker, IsTruncated: truncated}, nil
}
