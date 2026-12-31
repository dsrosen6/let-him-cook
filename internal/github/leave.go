package github

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"net/url"
	"time"
)

// Pages are those on which a person ends what an App can do.
type Pages struct {
	App      string // its name in addresses, or empty when GitHub didn't tell it
	Owner    string // of the App, or empty for the same reason
	Settings string // of the App, or of all Apps
	Installs string // of the App's owner
	Key      string // the fingerprint of the private key, as the App's page shows it
}

// Leave returns the pages for an App. When GitHub doesn't say which App it is, such as
// because its key was deleted, they are those for all Apps of the person.
func (s Server) Leave(ctx context.Context, app App, now time.Time) Pages {
	pages := Pages{Settings: s.Git + "/settings/apps", Installs: s.Git + "/settings/installations", Key: app.fingerprint()}
	about, err := s.about(ctx, app, now)
	if err != nil {
		return pages
	}
	pages.App, pages.Owner = about.Slug, about.Owner.Login
	switch about.Owner.Type {
	case "User":
		pages.Settings += "/" + url.PathEscape(about.Slug)
	case "Organization":
		pages.Settings = s.Git + "/organizations/" + url.PathEscape(about.Owner.Login) + "/settings/apps/" + url.PathEscape(about.Slug)
		pages.Installs = s.InstallsOf(about.Owner.Login)
	}
	return pages
}

// InstallsOf is the page with the Apps that are installed on an organization.
func (s Server) InstallsOf(organization string) string {
	return s.Git + "/organizations/" + url.PathEscape(organization) + "/settings/installations"
}

// fingerprint is empty for a damaged key.
func (a App) fingerprint() string {
	key, err := a.key()
	if err != nil {
		return ""
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(public)
	return "SHA256:" + base64.StdEncoding.EncodeToString(sum[:])
}
