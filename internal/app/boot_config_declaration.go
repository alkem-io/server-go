package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
)

var requiredPublicLinks = []string{"terms", "domain", "privacy", "support", "documentation"}
var optionalPublicLinks = []string{"about", "landing", "security", "blog", "feedback", "forumreleases", "impact", "inspiration", "innovationLibrary", "foundation", "contactsupport", "switchplan", "opensource", "releases", "help", "community", "newuser", "tips", "aup"}

func validatePublicConfigSources(d *ConfigDocument) error {
	if err := publicURL(d.Authentication.KratosPublicURL, false); err != nil {
		return fmt.Errorf("config authentication: %w", err)
	}
	if d.Authentication.Issuer != "" {
		if err := publicURL(d.Authentication.Issuer, false); err != nil {
			return fmt.Errorf("config authentication issuer: %w", err)
		}
	}
	return validateConfigLinks(d)
}

func validateConfigLinks(d *ConfigDocument) error {
	var links []ConfigLink
	decoder := json.NewDecoder(bytes.NewReader(d.Links))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&links); err != nil || links == nil {
		return fmt.Errorf("config: links must be a declared key/url list")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("config: links contain trailing JSON")
	}
	seen := map[string]bool{}
	for _, link := range links {
		ok := slices.Contains(requiredPublicLinks, link.Key) || slices.Contains(optionalPublicLinks, link.Key)
		if !ok || seen[link.Key] {
			return fmt.Errorf("config: unknown or duplicate link %q", link.Key)
		}
		if err := publicURL(link.URL, link.Key == "domain"); err != nil {
			return fmt.Errorf("config link %s: %w", link.Key, err)
		}
		seen[link.Key] = true
	}
	for _, key := range requiredPublicLinks {
		if !seen[key] {
			return fmt.Errorf("config: required link %s missing", key)
		}
	}
	return nil
}

func publicURL(value string, origin bool) error {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid public URL")
	}
	if origin && (u.Path != "" || u.RawQuery != "" || u.Fragment != "") {
		return fmt.Errorf("origin must have no path, query or fragment")
	}
	return nil
}
