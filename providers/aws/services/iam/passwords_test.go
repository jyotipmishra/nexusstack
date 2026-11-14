package iam

import (
	"context"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const goodPassword = "Correct-Horse-9"

// asUser returns a context signed with an IAM user's access key.
func (e *env) asUser(t *testing.T, user string) context.Context {
	t.Helper()
	key := must(e.s.CreateAccessKey(e.ctx, &gen.CreateAccessKeyRequest{UserName: user})).AccessKey.AccessKeyId
	return kernel.WithPrincipal(context.Background(), kernel.Principal{ID: key, Scope: kernel.PrincipalFrom(e.ctx).Scope})
}

func TestPasswordHashes(t *testing.T) {
	h := hashPassword("secret")
	if strings.Contains(h, "secret") || !passwordMatches("secret", h) || passwordMatches("Secret", h) {
		t.Fatal(h)
	}
	if hashPassword("secret") == h {
		t.Fatal("hashes should be salted")
	}
	parts := strings.Split(h, "$")
	for _, bad := range []string{"", "a$b$c", "x$0$" + parts[2] + "$" + parts[3], "x$y$" + parts[2] + "$" + parts[3], "x$1$!!$" + parts[3], "x$1$" + parts[2] + "$!!"} {
		if passwordMatches("secret", bad) {
			t.Errorf("%q matched", bad)
		}
	}
}

func TestDefaultPasswordRules(t *testing.T) {
	for password, ok := range map[string]bool{
		goodPassword:                     true,
		"abcDEF12":                       true,
		"abcdef1!":                       true,
		"Short1!":                        false,
		"alllowercaseandlong":            false,
		"lowerUPPER":                     false,
		strings.Repeat("Aa1!", 32) + "x": false,
	} {
		if err := checkPassword(password, passwordRules{}, false); (err == nil) != ok {
			t.Errorf("%q: %v", password, err)
		}
	}
}

func TestAccountPasswordPolicy(t *testing.T) {
	e := newEnv(t)
	wantCode(t, second(e.s.GetAccountPasswordPolicy(e.ctx, &gen.Unit{})), "NoSuchEntity")
	wantCode(t, second(e.s.DeleteAccountPasswordPolicy(e.ctx, &gen.Unit{})), "NoSuchEntity")
	must(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{MinimumPasswordLength: ptr(int32(12)), RequireSymbols: ptr(true),
		RequireNumbers: ptr(true), RequireUppercaseCharacters: ptr(true), RequireLowercaseCharacters: ptr(true), MaxPasswordAge: ptr(int32(90)),
		PasswordReusePrevention: ptr(int32(2)), AllowUsersToChangePassword: ptr(true)}))
	p := must(e.s.GetAccountPasswordPolicy(e.ctx, &gen.Unit{})).PasswordPolicy
	if *p.MinimumPasswordLength != 12 || !*p.RequireSymbols || !*p.ExpirePasswords || *p.MaxPasswordAge != 90 || *p.PasswordReusePrevention != 2 ||
		!*p.AllowUsersToChangePassword || *p.HardExpiry {
		t.Fatalf("%+v", p)
	}
	// Each requirement is enforced.
	r := passwordRules{MinLength: 12, Uppercase: true, Lowercase: true, Numbers: true, Symbols: true}
	for _, bad := range []string{"Aa1!short", "lowercase-only-1", "UPPERCASE-ONLY-1", "NoNumbersHere!!", "NoSymbolsHere12"} {
		if err := checkPassword(bad, r, true); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
	// Settings left out take their defaults.
	must(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{}))
	p = must(e.s.GetAccountPasswordPolicy(e.ctx, &gen.Unit{})).PasswordPolicy
	if *p.MinimumPasswordLength != 8 || *p.RequireSymbols || *p.ExpirePasswords || p.MaxPasswordAge != nil || p.PasswordReusePrevention != nil {
		t.Fatalf("%+v", p)
	}
	for _, in := range []gen.UpdateAccountPasswordPolicyRequest{
		{MinimumPasswordLength: ptr(int32(5))}, {MinimumPasswordLength: ptr(int32(129))}, {MaxPasswordAge: ptr(int32(0))},
		{MaxPasswordAge: ptr(int32(1096))}, {PasswordReusePrevention: ptr(int32(25))},
	} {
		wantCode(t, second(e.s.UpdateAccountPasswordPolicy(e.ctx, &in)), "InvalidInput")
	}
	must(e.s.DeleteAccountPasswordPolicy(e.ctx, &gen.Unit{}))
	wantCode(t, second(e.s.GetAccountPasswordPolicy(e.ctx, &gen.Unit{})), "NoSuchEntity")
}

func TestLoginProfiles(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	out := must(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ANA", Password: goodPassword, PasswordResetRequired: ptr(true)})).LoginProfile
	if out.UserName != "ana" || !*out.PasswordResetRequired || !out.CreateDate.Equal(start) {
		t.Fatalf("%+v", out)
	}
	wantCode(t, second(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: goodPassword})), "EntityAlreadyExists")
	if got := must(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "ana"})).LoginProfile; !*got.PasswordResetRequired {
		t.Fatalf("%+v", got)
	}
	// The password is never stored as given.
	var hash string
	if err := e.s.db.QueryRow(`SELECT hash FROM login_profiles`).Scan(&hash); err != nil || strings.Contains(hash, goodPassword) || !passwordMatches(goodPassword, hash) {
		t.Fatal(hash, err)
	}
	must(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", PasswordResetRequired: ptr(false)}))
	must(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "Another-Pass-7"}))
	if got := must(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "ana"})).LoginProfile; *got.PasswordResetRequired {
		t.Fatalf("%+v", got)
	}
	wantCode(t, second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "weak"})), "PasswordPolicyViolation")
	wantCode(t, second(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "missing", Password: goodPassword})), "NoSuchEntity")

	// A user with a login profile can't be deleted, and a renamed user keeps it.
	wantCode(t, second(e.s.DeleteUser(e.ctx, &gen.DeleteUserRequest{UserName: "ana"})), "DeleteConflict")
	must(e.s.UpdateUser(e.ctx, &gen.UpdateUserRequest{UserName: "ana", NewUserName: "ana.lopez"}))
	must(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "ana.lopez"}))
	must(e.s.DeleteLoginProfile(e.ctx, &gen.DeleteLoginProfileRequest{UserName: "ana.lopez"}))
	for _, err := range []error{
		second(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "ana.lopez"})),
		second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana.lopez", Password: goodPassword})),
		second(e.s.DeleteLoginProfile(e.ctx, &gen.DeleteLoginProfileRequest{UserName: "ana.lopez"})),
		second(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "missing"})),
		second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "missing"})),
		second(e.s.DeleteLoginProfile(e.ctx, &gen.DeleteLoginProfileRequest{UserName: "missing"})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
}

func TestPasswordReuse(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	must(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{PasswordReusePrevention: ptr(int32(2))}))
	must(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: "first-password"}))
	must(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "second-password"}))
	// The last two passwords can't be used again, but older ones can.
	wantCode(t, second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "first-password"})), "PasswordPolicyViolation")
	must(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "third-password"}))
	must(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "first-password"}))
}

func TestChangePasswordAndCaller(t *testing.T) {
	e := newEnv(t)
	e.user(t, "ana")
	ana := e.asUser(t, "ana")
	// A caller signing with a user's key is that user.
	if u := must(e.s.GetUser(ana, &gen.GetUserRequest{})).User; u.UserName != "ana" {
		t.Fatalf("%+v", u)
	}
	wantCode(t, second(e.s.GetLoginProfile(ana, &gen.GetLoginProfileRequest{})), "NoSuchEntity")
	wantCode(t, second(e.s.ChangePassword(ana, &gen.ChangePasswordRequest{OldPassword: "x", NewPassword: goodPassword})), "NoSuchEntity")
	must(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: goodPassword, PasswordResetRequired: ptr(true)}))
	wantCode(t, second(e.s.ChangePassword(ana, &gen.ChangePasswordRequest{OldPassword: "wrong", NewPassword: "New-Password-1"})), "AccessDenied")
	wantCode(t, second(e.s.ChangePassword(ana, &gen.ChangePasswordRequest{OldPassword: goodPassword, NewPassword: "weak"})), "PasswordPolicyViolation")
	must(e.s.ChangePassword(ana, &gen.ChangePasswordRequest{OldPassword: goodPassword, NewPassword: "New-Password-1"}))
	// Changing the password clears the reset requirement.
	if got := must(e.s.GetLoginProfile(ana, &gen.GetLoginProfileRequest{})).LoginProfile; got.UserName != "ana" || *got.PasswordResetRequired {
		t.Fatalf("%+v", got)
	}
	// The account's own credentials aren't an IAM user's.
	wantCode(t, second(e.s.ChangePassword(e.ctx, &gen.ChangePasswordRequest{OldPassword: "x", NewPassword: goodPassword})), "InvalidUserType")
	wantCode(t, second(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{})), "InvalidUserType")
}

func TestAccountAliases(t *testing.T) {
	e := newEnv(t)
	if got := must(e.s.ListAccountAliases(e.ctx, &gen.ListAccountAliasesRequest{})); len(got.AccountAliases) != 0 {
		t.Fatalf("%+v", got)
	}
	must(e.s.CreateAccountAlias(e.ctx, &gen.CreateAccountAliasRequest{AccountAlias: "acme-prod"}))
	// A new alias replaces the old one.
	must(e.s.CreateAccountAlias(e.ctx, &gen.CreateAccountAliasRequest{AccountAlias: "acme-production"}))
	if got := must(e.s.ListAccountAliases(e.ctx, &gen.ListAccountAliasesRequest{})); strings.Join(got.AccountAliases, ",") != "acme-production" {
		t.Fatalf("%+v", got)
	}
	// Aliases are unique across accounts.
	other := &env{s: e.s, ctx: as("222222222222")}
	wantCode(t, second(other.s.CreateAccountAlias(other.ctx, &gen.CreateAccountAliasRequest{AccountAlias: "acme-production"})), "EntityAlreadyExists")
	must(other.s.CreateAccountAlias(other.ctx, &gen.CreateAccountAliasRequest{AccountAlias: "acme-prod"}))
	for _, bad := range []string{"ab", "Acme", "acme--prod", "-acme", "acme-", strings.Repeat("a", 64), "acme_prod"} {
		wantCode(t, second(e.s.CreateAccountAlias(e.ctx, &gen.CreateAccountAliasRequest{AccountAlias: bad})), "InvalidInput")
	}
	wantCode(t, second(e.s.DeleteAccountAlias(e.ctx, &gen.DeleteAccountAliasRequest{AccountAlias: "acme-prod"})), "NoSuchEntity")
	must(e.s.DeleteAccountAlias(e.ctx, &gen.DeleteAccountAliasRequest{AccountAlias: "acme-production"}))
	if got := must(e.s.ListAccountAliases(e.ctx, &gen.ListAccountAliasesRequest{})); len(got.AccountAliases) != 0 {
		t.Fatalf("%+v", got)
	}
	wantCode(t, second(e.s.ListAccountAliases(e.ctx, &gen.ListAccountAliasesRequest{Marker: "x"})), "InvalidInput")
}

func TestPasswordDatabaseFailures(t *testing.T) {
	withProfile := func(t *testing.T, e *env) {
		e.user(t, "ana")
		must(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: goodPassword}))
	}
	withReuse := func(t *testing.T, e *env) {
		withProfile(t, e)
		must(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{PasswordReusePrevention: ptr(int32(2))}))
	}
	update := func(e *env) error {
		return second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", Password: "Other-Password-2"}))
	}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *env)
		inject  string
		call    func(*env) error
	}{
		{"save policy", nil, fail("INSERT", "account_settings"), func(e *env) error {
			return second(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{}))
		}},
		{"update policy", func(t *testing.T, e *env) {
			must(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{}))
		},
			fail("UPDATE", "account_settings"), func(e *env) error {
				return second(e.s.UpdateAccountPasswordPolicy(e.ctx, &gen.UpdateAccountPasswordPolicyRequest{}))
			}},
		{"read policy", nil, "DROP TABLE account_settings", func(e *env) error { return second(e.s.GetAccountPasswordPolicy(e.ctx, &gen.Unit{})) }},
		{"delete policy", nil, "DROP TABLE account_settings", func(e *env) error { return second(e.s.DeleteAccountPasswordPolicy(e.ctx, &gen.Unit{})) }},
		{"policy for a password", func(t *testing.T, e *env) { e.user(t, "ana") }, "DROP TABLE account_settings", func(e *env) error {
			return second(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: goodPassword}))
		}},
		{"insert profile", func(t *testing.T, e *env) { e.user(t, "ana") }, fail("INSERT", "login_profiles"), func(e *env) error {
			return second(e.s.CreateLoginProfile(e.ctx, &gen.CreateLoginProfileRequest{UserName: "ana", Password: goodPassword}))
		}},
		{"read history", withReuse, "DROP TABLE password_history", update},
		{"save hash", withProfile, fail("UPDATE", "login_profiles"), update},
		{"record history", withProfile, fail("INSERT", "password_history"), update},
		{"read profile", withProfile, "DROP TABLE login_profiles", func(e *env) error {
			return second(e.s.GetLoginProfile(e.ctx, &gen.GetLoginProfileRequest{UserName: "ana"}))
		}},
		{"save reset flag", withProfile, fail("UPDATE", "login_profiles"), func(e *env) error {
			return second(e.s.UpdateLoginProfile(e.ctx, &gen.UpdateLoginProfileRequest{UserName: "ana", PasswordResetRequired: ptr(true)}))
		}},
		{"delete profile", withProfile, fail("DELETE", "login_profiles"), func(e *env) error {
			return second(e.s.DeleteLoginProfile(e.ctx, &gen.DeleteLoginProfileRequest{UserName: "ana"}))
		}},
		{"delete history", withProfile, fail("DELETE", "password_history"), func(e *env) error {
			return second(e.s.DeleteLoginProfile(e.ctx, &gen.DeleteLoginProfileRequest{UserName: "ana"}))
		}},
		{"find caller", nil, "DROP TABLE access_keys", func(e *env) error { return second(e.s.GetUser(e.ctx, &gen.GetUserRequest{})) }},
		{"save alias", nil, fail("INSERT", "account_settings"), func(e *env) error {
			return second(e.s.CreateAccountAlias(e.ctx, &gen.CreateAccountAliasRequest{AccountAlias: "acme"}))
		}},
		{"list aliases", nil, "DROP TABLE account_settings", func(e *env) error { return second(e.s.ListAccountAliases(e.ctx, &gen.ListAccountAliasesRequest{})) }},
		{"delete alias", nil, "DROP TABLE account_settings", func(e *env) error {
			return second(e.s.DeleteAccountAlias(e.ctx, &gen.DeleteAccountAliasRequest{AccountAlias: "acme"}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.prepare != nil {
				tc.prepare(t, e)
			}
			execAll(t, e.s.db, tc.inject)
			wantInternal(t, tc.call(e))
		})
	}
	// Failures while changing a password.
	for _, tc := range []struct{ name, inject string }{
		{"read own profile", "DROP TABLE login_profiles"},
		{"clear reset flag", `CREATE TRIGGER f BEFORE UPDATE OF reset_required ON login_profiles BEGIN SELECT RAISE(ABORT, 'injected'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			withProfile(t, e)
			ana := e.asUser(t, "ana")
			execAll(t, e.s.db, tc.inject)
			wantInternal(t, second(e.s.ChangePassword(ana, &gen.ChangePasswordRequest{OldPassword: goodPassword, NewPassword: "New-Password-1"})))
		})
	}
}
