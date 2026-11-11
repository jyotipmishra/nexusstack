package iam

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

// Identity providers let users signed in elsewhere assume roles: OIDC providers for web
// identity tokens and SAML providers for SAML assertions. STS uses them to check federated
// sign-ins.
const (
	kindOIDC = "oidc"
	kindSAML = "saml"

	maxClientIDs      = 100
	maxClientID       = 255
	maxThumbprints    = 5
	maxProviderURL    = 255
	minSAMLMetadata   = 1000
	maxSAMLMetadata   = 10000000
	maxSAMLPrivateKey = 2
)

var (
	validThumbprint = regexp.MustCompile(`^[0-9A-Fa-f]{40}$`)
	samlName        = regexp.MustCompile(`^[\w._-]{1,128}$`)
	encryptionModes = []string{"Allowed", "Required"}
)

// oidcProvider is an OIDC provider as it's kept.
type oidcProvider struct {
	URL            string // Without its https:// scheme, as IAM returns it.
	ClientIDList   []string
	ThumbprintList []string
	Tags           []gen.Tag
	CreateDate     time.Time
}

// samlProvider is a SAML provider as it's kept. Private keys are listed by ID, but the keys
// themselves aren't kept, because assertions aren't decrypted here.
type samlProvider struct {
	Metadata       string
	UUID           string
	EncryptionMode string
	PrivateKeys    []gen.SAMLPrivateKey
	Tags           []gen.Tag
	CreateDate     time.Time
	ValidUntil     *time.Time
}

func noSuchProvider(kind, arn string) error {
	what := map[string]string{kindOIDC: "OpenIDConnect", kindSAML: "SAML"}[kind]
	return gen.NewNoSuchEntityExceptionError(what + " provider not found for arn " + arn)
}

// loadProvider reads a provider of a kind by its ARN.
func (s *Service) loadProvider(ctx context.Context, kind, arn string, into any) error {
	found, err := s.getJSON(ctx, into, `SELECT data FROM identity_providers WHERE account = ? AND kind = ? AND arn = ?`, account(ctx), kind, arn)
	if err == nil && !found {
		err = noSuchProvider(kind, arn)
	}
	return err
}

func (s *Service) saveProvider(ctx context.Context, arn string, p any) error {
	data, _ := json.Marshal(p) // Only strings, times and lists of them.
	_, err := s.db.ExecContext(ctx, `UPDATE identity_providers SET data = ? WHERE account = ? AND arn = ?`, string(data), account(ctx), arn)
	return err
}

func (s *Service) insertProvider(ctx context.Context, kind, arn string, p any) error {
	data, _ := json.Marshal(p) // Only strings, times and lists of them.
	_, err := s.db.ExecContext(ctx, `INSERT INTO identity_providers (account, kind, arn, data) VALUES (?, ?, ?, ?)`, account(ctx), kind, arn, string(data))
	if isUniqueViolation(err) {
		return gen.NewEntityAlreadyExistsExceptionError("Provider with arn " + arn + " already exists.")
	}
	return err
}

// providerArns lists the ARNs of a kind of provider, in order.
func (s *Service) providerArns(ctx context.Context, kind string) ([]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(arn), '[]') FROM (SELECT arn FROM identity_providers WHERE account = ? AND kind = ? ORDER BY arn)`,
		account(ctx), kind).Scan(&raw)
	var arns []string
	_ = json.Unmarshal([]byte(raw), &arns) // Produced by SQLite from text values.
	return arns, err
}

func (s *Service) deleteProvider(ctx context.Context, kind, arn string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM identity_providers WHERE account = ? AND kind = ? AND arn = ?`, account(ctx), kind, arn)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return noSuchProvider(kind, arn)
	}
	return nil
}

// ---- OIDC providers

func checkClientIDs(ids []string) error {
	if len(ids) > maxClientIDs {
		return gen.NewLimitExceededExceptionError("An OpenID Connect provider can have up to 100 client IDs.")
	}
	for _, id := range ids {
		if id == "" || len(id) > maxClientID {
			return invalidInput("Client IDs must have 1 to 255 characters")
		}
	}
	return nil
}

func checkThumbprints(prints []string) error {
	if len(prints) > maxThumbprints {
		return gen.NewLimitExceededExceptionError("An OpenID Connect provider can have up to 5 thumbprints.")
	}
	for _, p := range prints {
		if !validThumbprint.MatchString(p) {
			return invalidInput("Thumbprints must be 40 hexadecimal characters, the SHA-1 of the provider's certificate")
		}
	}
	return nil
}

// CreateOpenIDConnectProvider registers an OIDC provider by its HTTPS URL. Thumbprints are
// optional, as AWS now trusts the provider's certificate authority.
func (s *Service) CreateOpenIDConnectProvider(ctx context.Context, in *gen.CreateOpenIDConnectProviderRequest) (*gen.CreateOpenIDConnectProviderResponse, error) {
	host, ok := strings.CutPrefix(in.Url, "https://")
	host = strings.TrimSuffix(host, "/")
	if !ok || host == "" || len(in.Url) > maxProviderURL || strings.ContainsAny(host, " ?#") {
		return nil, invalidInput("Url must be an https:// URL of up to 255 characters, without a query or fragment")
	}
	if _, err := checkCommon("", "", in.Tags); err != nil {
		return nil, err
	}
	if err := firstErr(checkClientIDs(in.ClientIDList), checkThumbprints(in.ThumbprintList)); err != nil {
		return nil, err
	}
	arn := "arn:aws:iam::" + account(ctx) + ":oidc-provider/" + host
	p := oidcProvider{URL: host, ClientIDList: slices.Compact(slices.Sorted(slices.Values(in.ClientIDList))), ThumbprintList: in.ThumbprintList, Tags: in.Tags,
		CreateDate: *s.now()}
	if err := s.insertProvider(ctx, kindOIDC, arn, p); err != nil {
		return nil, err
	}
	return &gen.CreateOpenIDConnectProviderResponse{OpenIDConnectProviderArn: arn, Tags: in.Tags}, nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// GetOpenIDConnectProvider returns an OIDC provider.
func (s *Service) GetOpenIDConnectProvider(ctx context.Context, in *gen.GetOpenIDConnectProviderRequest) (*gen.GetOpenIDConnectProviderResponse, error) {
	var p oidcProvider
	if err := s.loadProvider(ctx, kindOIDC, in.OpenIDConnectProviderArn, &p); err != nil {
		return nil, err
	}
	return &gen.GetOpenIDConnectProviderResponse{Url: p.URL, ClientIDList: p.ClientIDList, ThumbprintList: p.ThumbprintList, Tags: p.Tags, CreateDate: &p.CreateDate}, nil
}

// ListOpenIDConnectProviders lists the account's OIDC providers.
func (s *Service) ListOpenIDConnectProviders(ctx context.Context, _ *gen.ListOpenIDConnectProvidersRequest) (*gen.ListOpenIDConnectProvidersResponse, error) {
	arns, err := s.providerArns(ctx, kindOIDC)
	if err != nil {
		return nil, err
	}
	out := &gen.ListOpenIDConnectProvidersResponse{OpenIDConnectProviderList: []gen.OpenIDConnectProviderListEntry{}}
	for _, arn := range arns {
		out.OpenIDConnectProviderList = append(out.OpenIDConnectProviderList, gen.OpenIDConnectProviderListEntry{Arn: arn})
	}
	return out, nil
}

// changeOIDC applies a change to an OIDC provider and saves it.
func (s *Service) changeOIDC(ctx context.Context, arn string, change func(*oidcProvider) error) error {
	var p oidcProvider
	if err := s.loadProvider(ctx, kindOIDC, arn, &p); err != nil {
		return err
	}
	if err := change(&p); err != nil {
		return err
	}
	return s.saveProvider(ctx, arn, p)
}

// AddClientIDToOpenIDConnectProvider adds an audience. Adding one already there changes nothing.
func (s *Service) AddClientIDToOpenIDConnectProvider(ctx context.Context, in *gen.AddClientIDToOpenIDConnectProviderRequest) (*gen.Unit, error) {
	err := s.changeOIDC(ctx, in.OpenIDConnectProviderArn, func(p *oidcProvider) error {
		ids := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(p.ClientIDList), in.ClientID))))
		if err := checkClientIDs(ids); err != nil {
			return err
		}
		p.ClientIDList = ids
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// RemoveClientIDFromOpenIDConnectProvider removes an audience. Removing one that isn't there
// succeeds, as on AWS.
func (s *Service) RemoveClientIDFromOpenIDConnectProvider(ctx context.Context, in *gen.RemoveClientIDFromOpenIDConnectProviderRequest) (*gen.Unit, error) {
	err := s.changeOIDC(ctx, in.OpenIDConnectProviderArn, func(p *oidcProvider) error {
		p.ClientIDList = slices.DeleteFunc(p.ClientIDList, func(id string) bool { return id == in.ClientID })
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UpdateOpenIDConnectProviderThumbprint replaces a provider's thumbprints.
func (s *Service) UpdateOpenIDConnectProviderThumbprint(ctx context.Context, in *gen.UpdateOpenIDConnectProviderThumbprintRequest) (*gen.Unit, error) {
	if err := checkThumbprints(in.ThumbprintList); err != nil {
		return nil, err
	}
	err := s.changeOIDC(ctx, in.OpenIDConnectProviderArn, func(p *oidcProvider) error {
		p.ThumbprintList = in.ThumbprintList
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteOpenIDConnectProvider deletes an OIDC provider.
func (s *Service) DeleteOpenIDConnectProvider(ctx context.Context, in *gen.DeleteOpenIDConnectProviderRequest) (*gen.Unit, error) {
	if err := s.deleteProvider(ctx, kindOIDC, in.OpenIDConnectProviderArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// TagOpenIDConnectProvider adds tags to an OIDC provider.
func (s *Service) TagOpenIDConnectProvider(ctx context.Context, in *gen.TagOpenIDConnectProviderRequest) (*gen.Unit, error) {
	err := s.changeOIDC(ctx, in.OpenIDConnectProviderArn, func(p *oidcProvider) error {
		var err error
		p.Tags, err = mergeTags(p.Tags, in.Tags)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagOpenIDConnectProvider removes tags from an OIDC provider.
func (s *Service) UntagOpenIDConnectProvider(ctx context.Context, in *gen.UntagOpenIDConnectProviderRequest) (*gen.Unit, error) {
	err := s.changeOIDC(ctx, in.OpenIDConnectProviderArn, func(p *oidcProvider) error {
		p.Tags = removeTags(p.Tags, in.TagKeys)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListOpenIDConnectProviderTags lists an OIDC provider's tags, a page at a time.
func (s *Service) ListOpenIDConnectProviderTags(ctx context.Context, in *gen.ListOpenIDConnectProviderTagsRequest) (*gen.ListOpenIDConnectProviderTagsResponse, error) {
	var p oidcProvider
	if err := s.loadProvider(ctx, kindOIDC, in.OpenIDConnectProviderArn, &p); err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(p.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListOpenIDConnectProviderTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- SAML providers

// samlValidUntil checks that a metadata document is SAML metadata, returning the time its
// EntityDescriptor says it's valid until, if it says.
func samlValidUntil(doc string) (*time.Time, error) {
	if len(doc) < minSAMLMetadata || len(doc) > maxSAMLMetadata {
		return nil, invalidInput("SAMLMetadataDocument must have 1,000 to 10,000,000 characters")
	}
	d := xml.NewDecoder(bytes.NewReader([]byte(doc)))
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil, invalidInput("SAMLMetadataDocument must contain an EntityDescriptor")
		}
		if err != nil {
			return nil, invalidInput("SAMLMetadataDocument isn't valid XML: " + err.Error())
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "EntityDescriptor" {
			continue
		}
		for _, a := range start.Attr {
			if a.Name.Local != "validUntil" {
				continue
			}
			t, err := time.Parse(time.RFC3339, a.Value)
			if err != nil {
				return nil, invalidInput("The EntityDescriptor's validUntil isn't a valid time")
			}
			t = t.UTC()
			return &t, nil
		}
		return nil, nil
	}
}

// checkPrivateKey checks that a key is a PEM-encoded private key, returning the ID it's
// listed by.
func checkPrivateKey(key string) (string, error) {
	block, _ := pem.Decode([]byte(key))
	if block == nil || !strings.HasSuffix(block.Type, "PRIVATE KEY") {
		return "", invalidInput("AddPrivateKey must be a PEM-encoded private key")
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id) // crypto/rand never fails on supported platforms.
	return strings.ToUpper(hex.EncodeToString(id)), nil
}

// applySAML applies the settings CreateSAMLProvider and UpdateSAMLProvider share.
func (s *Service) applySAML(p *samlProvider, metadata, mode, addKey, removeKey string) error {
	if metadata != "" {
		until, err := samlValidUntil(metadata)
		if err != nil {
			return err
		}
		p.Metadata, p.ValidUntil = metadata, until
	}
	if mode != "" {
		if !slices.Contains(encryptionModes, mode) {
			return invalidInput("AssertionEncryptionMode must be Allowed or Required")
		}
		p.EncryptionMode = mode
	}
	if removeKey != "" {
		kept := slices.DeleteFunc(slices.Clone(p.PrivateKeys), func(k gen.SAMLPrivateKey) bool { return k.KeyId == removeKey })
		if len(kept) == len(p.PrivateKeys) {
			return invalidInput("No private key with ID " + removeKey + " is attached to the provider")
		}
		p.PrivateKeys = kept
	}
	if addKey != "" {
		id, err := checkPrivateKey(addKey)
		if err != nil {
			return err
		}
		if len(p.PrivateKeys) >= maxSAMLPrivateKey {
			return gen.NewLimitExceededExceptionError("A SAML provider can have up to 2 private keys.")
		}
		p.PrivateKeys = append(p.PrivateKeys, gen.SAMLPrivateKey{KeyId: id, Timestamp: s.now()})
	}
	if p.EncryptionMode == "Required" && len(p.PrivateKeys) == 0 {
		return invalidInput("Requiring encrypted assertions needs a private key to decrypt them")
	}
	return nil
}

// CreateSAMLProvider registers a SAML provider from its metadata document.
func (s *Service) CreateSAMLProvider(ctx context.Context, in *gen.CreateSAMLProviderRequest) (*gen.CreateSAMLProviderResponse, error) {
	if !samlName.MatchString(in.Name) {
		return nil, invalidInput("Name must have 1 to 128 letters, numbers and the characters ._-")
	}
	if in.SAMLMetadataDocument == "" {
		return nil, invalidInput("SAMLMetadataDocument must have 1,000 to 10,000,000 characters")
	}
	if _, err := checkCommon("", "", in.Tags); err != nil {
		return nil, err
	}
	p := samlProvider{UUID: newUUID(), EncryptionMode: "Allowed", Tags: in.Tags, CreateDate: *s.now()}
	if err := s.applySAML(&p, in.SAMLMetadataDocument, in.AssertionEncryptionMode, in.AddPrivateKey, ""); err != nil {
		return nil, err
	}
	arn := "arn:aws:iam::" + account(ctx) + ":saml-provider/" + in.Name
	if err := s.insertProvider(ctx, kindSAML, arn, p); err != nil {
		return nil, err
	}
	return &gen.CreateSAMLProviderResponse{SAMLProviderArn: arn, Tags: in.Tags}, nil
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms.
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// GetSAMLProvider returns a SAML provider.
func (s *Service) GetSAMLProvider(ctx context.Context, in *gen.GetSAMLProviderRequest) (*gen.GetSAMLProviderResponse, error) {
	var p samlProvider
	if err := s.loadProvider(ctx, kindSAML, in.SAMLProviderArn, &p); err != nil {
		return nil, err
	}
	return &gen.GetSAMLProviderResponse{SAMLMetadataDocument: p.Metadata, SAMLProviderUUID: p.UUID, AssertionEncryptionMode: p.EncryptionMode,
		PrivateKeyList: p.PrivateKeys, Tags: p.Tags, CreateDate: &p.CreateDate, ValidUntil: p.ValidUntil}, nil
}

// ListSAMLProviders lists the account's SAML providers.
func (s *Service) ListSAMLProviders(ctx context.Context, _ *gen.ListSAMLProvidersRequest) (*gen.ListSAMLProvidersResponse, error) {
	providers, err := listJSON[struct {
		Arn  string
		Data samlProvider
	}](ctx, s.db, `SELECT json_object('Arn', arn, 'Data', json(data)) AS data FROM identity_providers WHERE account = ? AND kind = ? ORDER BY arn`, account(ctx), kindSAML)
	if err != nil {
		return nil, err
	}
	out := &gen.ListSAMLProvidersResponse{SAMLProviderList: []gen.SAMLProviderListEntry{}}
	for _, p := range providers {
		out.SAMLProviderList = append(out.SAMLProviderList, gen.SAMLProviderListEntry{Arn: p.Arn, CreateDate: &p.Data.CreateDate, ValidUntil: p.Data.ValidUntil})
	}
	return out, nil
}

// changeSAML applies a change to a SAML provider and saves it.
func (s *Service) changeSAML(ctx context.Context, arn string, change func(*samlProvider) error) error {
	var p samlProvider
	if err := s.loadProvider(ctx, kindSAML, arn, &p); err != nil {
		return err
	}
	if err := change(&p); err != nil {
		return err
	}
	return s.saveProvider(ctx, arn, p)
}

// UpdateSAMLProvider replaces a provider's metadata, changes how assertions must be
// encrypted, or adds or removes a private key.
func (s *Service) UpdateSAMLProvider(ctx context.Context, in *gen.UpdateSAMLProviderRequest) (*gen.UpdateSAMLProviderResponse, error) {
	err := s.changeSAML(ctx, in.SAMLProviderArn, func(p *samlProvider) error {
		return s.applySAML(p, in.SAMLMetadataDocument, in.AssertionEncryptionMode, in.AddPrivateKey, in.RemovePrivateKey)
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateSAMLProviderResponse{SAMLProviderArn: in.SAMLProviderArn}, nil
}

// DeleteSAMLProvider deletes a SAML provider.
func (s *Service) DeleteSAMLProvider(ctx context.Context, in *gen.DeleteSAMLProviderRequest) (*gen.Unit, error) {
	if err := s.deleteProvider(ctx, kindSAML, in.SAMLProviderArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// TagSAMLProvider adds tags to a SAML provider.
func (s *Service) TagSAMLProvider(ctx context.Context, in *gen.TagSAMLProviderRequest) (*gen.Unit, error) {
	err := s.changeSAML(ctx, in.SAMLProviderArn, func(p *samlProvider) error {
		var err error
		p.Tags, err = mergeTags(p.Tags, in.Tags)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagSAMLProvider removes tags from a SAML provider.
func (s *Service) UntagSAMLProvider(ctx context.Context, in *gen.UntagSAMLProviderRequest) (*gen.Unit, error) {
	err := s.changeSAML(ctx, in.SAMLProviderArn, func(p *samlProvider) error {
		p.Tags = removeTags(p.Tags, in.TagKeys)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListSAMLProviderTags lists a SAML provider's tags, a page at a time.
func (s *Service) ListSAMLProviderTags(ctx context.Context, in *gen.ListSAMLProviderTagsRequest) (*gen.ListSAMLProviderTagsResponse, error) {
	var p samlProvider
	if err := s.loadProvider(ctx, kindSAML, in.SAMLProviderArn, &p); err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(p.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListSAMLProviderTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}
