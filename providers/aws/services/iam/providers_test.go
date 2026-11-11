package iam

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"strconv"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const (
	oidcURL    = "https://token.actions.githubusercontent.com"
	oidcArn    = "arn:aws:iam::111111111111:oidc-provider/token.actions.githubusercontent.com"
	samlArn    = "arn:aws:iam::111111111111:saml-provider/Okta"
	thumbprint = "6938fd4d98bab03faadb97b34396831e3780aea1"
)

// samlMetadata returns IdP metadata long enough for IAM, with the validUntil given, if any.
func samlMetadata(validUntil string) string {
	attr := ""
	if validUntil != "" {
		attr = ` validUntil="` + validUntil + `"`
	}
	return `<?xml version="1.0"?><md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com"` + attr + `>` +
		`<md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><md:KeyDescriptor use="signing"><ds:KeyInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#">` +
		`<ds:X509Data><ds:X509Certificate>` + strings.Repeat("MIIC", 250) + `</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>` +
		`<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://idp.example.com/sso"/></md:IDPSSODescriptor></md:EntityDescriptor>`
}

func privateKey(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestOpenIDConnectProviders(t *testing.T) {
	e := newEnv(t)
	out := must(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: oidcURL + "/", ClientIDList: []string{"sts.amazonaws.com", "sts.amazonaws.com"},
		ThumbprintList: []string{thumbprint}, Tags: []gen.Tag{{Key: "ci", Value: "github"}}}))
	if out.OpenIDConnectProviderArn != oidcArn || len(out.Tags) != 1 {
		t.Fatalf("%+v", out)
	}
	// The URL comes back without its scheme, and client IDs without duplicates.
	got := must(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn}))
	if got.Url != "token.actions.githubusercontent.com" || strings.Join(got.ClientIDList, ",") != "sts.amazonaws.com" || got.ThumbprintList[0] != thumbprint ||
		!got.CreateDate.Equal(start) {
		t.Fatalf("%+v", got)
	}
	// Thumbprints are optional.
	must(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: "https://accounts.google.com"}))
	if list := must(e.s.ListOpenIDConnectProviders(e.ctx, &gen.ListOpenIDConnectProvidersRequest{})); len(list.OpenIDConnectProviderList) != 2 ||
		list.OpenIDConnectProviderList[0].Arn != "arn:aws:iam::111111111111:oidc-provider/accounts.google.com" {
		t.Fatalf("%+v", list)
	}
	must(e.s.AddClientIDToOpenIDConnectProvider(e.ctx, &gen.AddClientIDToOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, ClientID: "app"}))
	must(e.s.AddClientIDToOpenIDConnectProvider(e.ctx, &gen.AddClientIDToOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, ClientID: "app"}))
	must(e.s.RemoveClientIDFromOpenIDConnectProvider(e.ctx, &gen.RemoveClientIDFromOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, ClientID: "sts.amazonaws.com"}))
	must(e.s.RemoveClientIDFromOpenIDConnectProvider(e.ctx, &gen.RemoveClientIDFromOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, ClientID: "absent"}))
	must(e.s.UpdateOpenIDConnectProviderThumbprint(e.ctx, &gen.UpdateOpenIDConnectProviderThumbprintRequest{OpenIDConnectProviderArn: oidcArn,
		ThumbprintList: []string{strings.Repeat("a", 40)}}))
	got = must(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn}))
	if strings.Join(got.ClientIDList, ",") != "app" || got.ThumbprintList[0] != strings.Repeat("a", 40) {
		t.Fatalf("%+v", got)
	}
	must(e.s.TagOpenIDConnectProvider(e.ctx, &gen.TagOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, Tags: []gen.Tag{{Key: "env", Value: "prod"}}}))
	must(e.s.UntagOpenIDConnectProvider(e.ctx, &gen.UntagOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, TagKeys: []string{"ci"}}))
	if tags := must(e.s.ListOpenIDConnectProviderTags(e.ctx, &gen.ListOpenIDConnectProviderTagsRequest{OpenIDConnectProviderArn: oidcArn})); len(tags.Tags) != 1 ||
		tags.Tags[0].Key != "env" {
		t.Fatalf("%+v", tags)
	}
	must(e.s.DeleteOpenIDConnectProvider(e.ctx, &gen.DeleteOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn}))
	wantCode(t, second(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn})), "NoSuchEntity")
}

func TestOpenIDConnectProviderErrors(t *testing.T) {
	e := newEnv(t)
	must(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: oidcURL}))
	wantCode(t, second(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: oidcURL})), "EntityAlreadyExists")
	many := make([]string, 101)
	for i := range many {
		many[i] = "client-" + strconv.Itoa(i)
	}
	for _, tc := range []struct {
		in   gen.CreateOpenIDConnectProviderRequest
		want string
	}{
		{gen.CreateOpenIDConnectProviderRequest{Url: "http://insecure.example.com"}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://"}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://a.example.com/?q=1"}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://" + strings.Repeat("a", 250)}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", ClientIDList: []string{""}}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", ClientIDList: []string{strings.Repeat("c", 256)}}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", ClientIDList: many}, "LimitExceeded"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", ThumbprintList: []string{"short"}}, "InvalidInput"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", ThumbprintList: []string{thumbprint, thumbprint, thumbprint, thumbprint, thumbprint, thumbprint}}, "LimitExceeded"},
		{gen.CreateOpenIDConnectProviderRequest{Url: "https://b.example.com", Tags: []gen.Tag{{Key: "aws:x"}}}, "InvalidInput"},
	} {
		wantCode(t, second(e.s.CreateOpenIDConnectProvider(e.ctx, &tc.in)), tc.want)
	}
	wantCode(t, second(e.s.AddClientIDToOpenIDConnectProvider(e.ctx, &gen.AddClientIDToOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn})), "InvalidInput")
	wantCode(t, second(e.s.UpdateOpenIDConnectProviderThumbprint(e.ctx, &gen.UpdateOpenIDConnectProviderThumbprintRequest{OpenIDConnectProviderArn: oidcArn,
		ThumbprintList: []string{"bad"}})), "InvalidInput")
	wantCode(t, second(e.s.TagOpenIDConnectProvider(e.ctx, &gen.TagOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, Tags: []gen.Tag{{Key: ""}}})), "InvalidInput")
	wantCode(t, second(e.s.ListOpenIDConnectProviderTags(e.ctx, &gen.ListOpenIDConnectProviderTagsRequest{OpenIDConnectProviderArn: oidcArn, Marker: "x"})), "InvalidInput")
	missing := "arn:aws:iam::111111111111:oidc-provider/missing.example.com"
	for _, err := range []error{
		second(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing})),
		second(e.s.AddClientIDToOpenIDConnectProvider(e.ctx, &gen.AddClientIDToOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing, ClientID: "c"})),
		second(e.s.RemoveClientIDFromOpenIDConnectProvider(e.ctx, &gen.RemoveClientIDFromOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing, ClientID: "c"})),
		second(e.s.UpdateOpenIDConnectProviderThumbprint(e.ctx, &gen.UpdateOpenIDConnectProviderThumbprintRequest{OpenIDConnectProviderArn: missing})),
		second(e.s.DeleteOpenIDConnectProvider(e.ctx, &gen.DeleteOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing})),
		second(e.s.TagOpenIDConnectProvider(e.ctx, &gen.TagOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing})),
		second(e.s.UntagOpenIDConnectProvider(e.ctx, &gen.UntagOpenIDConnectProviderRequest{OpenIDConnectProviderArn: missing})),
		second(e.s.ListOpenIDConnectProviderTags(e.ctx, &gen.ListOpenIDConnectProviderTagsRequest{OpenIDConnectProviderArn: missing})),
		// A SAML provider's ARN doesn't name an OIDC provider.
		second(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: samlArn})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
}

func TestSAMLProviders(t *testing.T) {
	e := newEnv(t)
	key := privateKey(t)
	out := must(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Okta", SAMLMetadataDocument: samlMetadata("2030-01-01T00:00:00Z"),
		AddPrivateKey: key, Tags: []gen.Tag{{Key: "idp", Value: "okta"}}}))
	if out.SAMLProviderArn != samlArn || len(out.Tags) != 1 {
		t.Fatalf("%+v", out)
	}
	got := must(e.s.GetSAMLProvider(e.ctx, &gen.GetSAMLProviderRequest{SAMLProviderArn: samlArn}))
	if got.ValidUntil == nil || got.ValidUntil.Year() != 2030 || got.AssertionEncryptionMode != "Allowed" || len(got.PrivateKeyList) != 1 ||
		len(got.PrivateKeyList[0].KeyId) != 32 || len(got.SAMLProviderUUID) != 36 || !strings.Contains(got.SAMLMetadataDocument, "EntityDescriptor") {
		t.Fatalf("%+v", got)
	}
	// Metadata without validUntil has no expiry.
	must(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Azure", SAMLMetadataDocument: samlMetadata("")}))
	list := must(e.s.ListSAMLProviders(e.ctx, &gen.ListSAMLProvidersRequest{}))
	if len(list.SAMLProviderList) != 2 || list.SAMLProviderList[0].ValidUntil != nil || list.SAMLProviderList[1].ValidUntil == nil || list.SAMLProviderList[1].Arn != samlArn {
		t.Fatalf("%+v", list)
	}

	// Keys can be added, up to two, and removed. Encryption can then be required.
	must(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, AddPrivateKey: privateKey(t), AssertionEncryptionMode: "Required"}))
	wantCode(t, second(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, AddPrivateKey: key})), "LimitExceeded")
	keys := must(e.s.GetSAMLProvider(e.ctx, &gen.GetSAMLProviderRequest{SAMLProviderArn: samlArn})).PrivateKeyList
	must(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, RemovePrivateKey: keys[0].KeyId}))
	// The last key can't go while encryption is required.
	wantCode(t, second(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, RemovePrivateKey: keys[1].KeyId})), "InvalidInput")
	out2 := must(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, SAMLMetadataDocument: samlMetadata(""), AssertionEncryptionMode: "Allowed",
		RemovePrivateKey: keys[1].KeyId}))
	if out2.SAMLProviderArn != samlArn {
		t.Fatalf("%+v", out2)
	}
	if got := must(e.s.GetSAMLProvider(e.ctx, &gen.GetSAMLProviderRequest{SAMLProviderArn: samlArn})); got.ValidUntil != nil || len(got.PrivateKeyList) != 0 {
		t.Fatalf("%+v", got)
	}

	must(e.s.TagSAMLProvider(e.ctx, &gen.TagSAMLProviderRequest{SAMLProviderArn: samlArn, Tags: []gen.Tag{{Key: "env", Value: "prod"}}}))
	must(e.s.UntagSAMLProvider(e.ctx, &gen.UntagSAMLProviderRequest{SAMLProviderArn: samlArn, TagKeys: []string{"idp"}}))
	if tags := must(e.s.ListSAMLProviderTags(e.ctx, &gen.ListSAMLProviderTagsRequest{SAMLProviderArn: samlArn})); len(tags.Tags) != 1 || tags.Tags[0].Key != "env" {
		t.Fatalf("%+v", tags)
	}
	must(e.s.DeleteSAMLProvider(e.ctx, &gen.DeleteSAMLProviderRequest{SAMLProviderArn: samlArn}))
	wantCode(t, second(e.s.GetSAMLProvider(e.ctx, &gen.GetSAMLProviderRequest{SAMLProviderArn: samlArn})), "NoSuchEntity")
}

func TestSAMLProviderErrors(t *testing.T) {
	e := newEnv(t)
	must(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Okta", SAMLMetadataDocument: samlMetadata("")}))
	wantCode(t, second(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Okta", SAMLMetadataDocument: samlMetadata("")})), "EntityAlreadyExists")
	notPrivate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}))
	padding := strings.Repeat(" ", 1000)
	for _, in := range []gen.CreateSAMLProviderRequest{
		{Name: "bad name", SAMLMetadataDocument: samlMetadata("")},
		{Name: "p"},
		{Name: "p", SAMLMetadataDocument: "<EntityDescriptor/>"},
		{Name: "p", SAMLMetadataDocument: strings.Repeat("x", 10000001)},
		{Name: "p", SAMLMetadataDocument: "<a>" + padding},
		{Name: "p", SAMLMetadataDocument: "<Other>" + padding + "</Other>"},
		{Name: "p", SAMLMetadataDocument: samlMetadata("next tuesday")},
		{Name: "p", SAMLMetadataDocument: samlMetadata(""), AssertionEncryptionMode: "Sometimes"},
		{Name: "p", SAMLMetadataDocument: samlMetadata(""), AssertionEncryptionMode: "Required"},
		{Name: "p", SAMLMetadataDocument: samlMetadata(""), AddPrivateKey: "not a key"},
		{Name: "p", SAMLMetadataDocument: samlMetadata(""), AddPrivateKey: notPrivate},
		{Name: "p", SAMLMetadataDocument: samlMetadata(""), Tags: []gen.Tag{{Key: "aws:x"}}},
	} {
		wantCode(t, second(e.s.CreateSAMLProvider(e.ctx, &in)), "InvalidInput")
	}
	wantCode(t, second(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, RemovePrivateKey: "absent"})), "InvalidInput")
	wantCode(t, second(e.s.TagSAMLProvider(e.ctx, &gen.TagSAMLProviderRequest{SAMLProviderArn: samlArn, Tags: []gen.Tag{{Key: ""}}})), "InvalidInput")
	wantCode(t, second(e.s.ListSAMLProviderTags(e.ctx, &gen.ListSAMLProviderTagsRequest{SAMLProviderArn: samlArn, Marker: "x"})), "InvalidInput")
	missing := "arn:aws:iam::111111111111:saml-provider/missing"
	for _, err := range []error{
		second(e.s.GetSAMLProvider(e.ctx, &gen.GetSAMLProviderRequest{SAMLProviderArn: missing})),
		second(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: missing})),
		second(e.s.DeleteSAMLProvider(e.ctx, &gen.DeleteSAMLProviderRequest{SAMLProviderArn: missing})),
		second(e.s.TagSAMLProvider(e.ctx, &gen.TagSAMLProviderRequest{SAMLProviderArn: missing})),
		second(e.s.UntagSAMLProvider(e.ctx, &gen.UntagSAMLProviderRequest{SAMLProviderArn: missing})),
		second(e.s.ListSAMLProviderTags(e.ctx, &gen.ListSAMLProviderTagsRequest{SAMLProviderArn: missing})),
	} {
		wantCode(t, err, "NoSuchEntity")
	}
}

func TestProviderDatabaseFailures(t *testing.T) {
	withBoth := func(t *testing.T, e *env) {
		must(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: oidcURL}))
		must(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Okta", SAMLMetadataDocument: samlMetadata("")}))
	}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *env)
		inject  string
		call    func(*env) error
	}{
		{"insert provider", nil, fail("INSERT", "identity_providers"), func(e *env) error {
			return second(e.s.CreateOpenIDConnectProvider(e.ctx, &gen.CreateOpenIDConnectProviderRequest{Url: oidcURL}))
		}},
		{"insert SAML provider", nil, fail("INSERT", "identity_providers"), func(e *env) error {
			return second(e.s.CreateSAMLProvider(e.ctx, &gen.CreateSAMLProviderRequest{Name: "Okta", SAMLMetadataDocument: samlMetadata("")}))
		}},
		{"read provider", nil, "DROP TABLE identity_providers", func(e *env) error {
			return second(e.s.GetOpenIDConnectProvider(e.ctx, &gen.GetOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn}))
		}},
		{"list OIDC providers", nil, "DROP TABLE identity_providers", func(e *env) error {
			return second(e.s.ListOpenIDConnectProviders(e.ctx, &gen.ListOpenIDConnectProvidersRequest{}))
		}},
		{"list SAML providers", nil, "DROP TABLE identity_providers", func(e *env) error {
			return second(e.s.ListSAMLProviders(e.ctx, &gen.ListSAMLProvidersRequest{}))
		}},
		{"save OIDC provider", withBoth, fail("UPDATE", "identity_providers"), func(e *env) error {
			return second(e.s.AddClientIDToOpenIDConnectProvider(e.ctx, &gen.AddClientIDToOpenIDConnectProviderRequest{OpenIDConnectProviderArn: oidcArn, ClientID: "c"}))
		}},
		{"save SAML provider", withBoth, fail("UPDATE", "identity_providers"), func(e *env) error {
			return second(e.s.UpdateSAMLProvider(e.ctx, &gen.UpdateSAMLProviderRequest{SAMLProviderArn: samlArn, AssertionEncryptionMode: "Allowed"}))
		}},
		{"delete provider", withBoth, fail("DELETE", "identity_providers"), func(e *env) error {
			return second(e.s.DeleteSAMLProvider(e.ctx, &gen.DeleteSAMLProviderRequest{SAMLProviderArn: samlArn}))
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
}
