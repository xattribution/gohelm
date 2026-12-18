package policy

import (
	"net/url"
	"strings"
)

// identityProviders are the sign-in services organizations commonly send
// their users through. A pop-up to one of them is a sign-in even when no
// list names it: the user signs in there themselves, and the agent never
// reads it.
var identityProviders = []string{
	"okta.com", "oktapreview.com", "okta-emea.com", "okta-gov.com",
	"login.microsoftonline.com", "login.microsoftonline.us", "login.microsoft.com", "login.live.com", "login.windows.net",
	"accounts.google.com",
}

// signInWords mark a host label or path piece as a sign-in step.
var signInWords = map[string]bool{
	"login": true, "logon": true, "signin": true, "sign-in": true, "sso": true, "saml": true, "saml2": true,
	"oauth": true, "oauth2": true, "authorize": true, "openid": true, "oidc": true, "adfs": true, "idp": true,
	"cac": true, "piv": true, "auth": true, "authenticate": true, "authentication": true,
}

// IdentityProvider says whether host is a well-known sign-in service.
func IdentityProvider(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range identityProviders {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// LooksLikeSignIn says whether an address is a sign-in step: a well-known
// sign-in service, or a host label or path piece such as login, sso, saml,
// cac or piv. It's a hint about what a page's pop-up is for, never a
// reason to open a site the rules refuse.
func LooksLikeSignIn(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if IdentityProvider(host) {
		return true
	}
	for _, l := range strings.Split(host, ".") {
		if signInWords[l] {
			return true
		}
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(u.Path), func(r rune) bool { return r == '/' || r == '.' || r == '_' }) {
		if signInWords[part] {
			return true
		}
		for _, w := range strings.Split(part, "-") {
			if signInWords[w] && w != "auth" {
				return true
			}
		}
	}
	return false
}
