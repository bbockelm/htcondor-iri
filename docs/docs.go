// Package docs holds the htcondor-iri documentation as Markdown, for the
// web UI to serve.
//
// The pages use fixed example values (the Vocabulary) where a deployment's
// own values belong: the public URL, the issuer URL, the schedd's host and
// the facility name. A page rendered for one deployment replaces them with
// Replacer.
package docs

import (
	"embed"
	"strings"
)

// FS holds the documentation the web UI serves: README.md (the index)
// and the using and operating trees, at those paths. The design notes in
// design_notes are not part of it; the index links them on GitHub.
//
//go:embed README.md using operating
var FS embed.FS

// Sections are the directories of FS that hold pages.
var Sections = []string{"using", "operating"}

// RepoURL is the base the index's links to files outside FS start with:
// the repository's main branch on GitHub.
const RepoURL = "https://github.com/bbockelm/htcondor-iri/blob/main/"

// Key names the deployment value that replaces a canonical example value.
type Key string

// Keys.
const (
	// KeyIssuerURL is the off-host SciTokens issuer's URL (IRI_ISSUER_URL,
	// which defaults to IRI_PUBLIC_URL + "/issuer"). It exists only in the
	// REMOTE topology.
	KeyIssuerURL Key = "IRI_ISSUER_URL"
	// KeyPublicURL is IRI_PUBLIC_URL: the URL clients reach the server at,
	// without /api/v2 and without a trailing slash.
	KeyPublicURL Key = "IRI_PUBLIC_URL"
	// KeyScheddHost is the schedd's host name: the host part of
	// IRI_SCHEDD_NAME, or the server's own host when co-located.
	KeyScheddHost Key = "SCHEDD_HOST"
	// KeyFacilityName is IRI_FACILITY_NAME.
	KeyFacilityName Key = "IRI_FACILITY_NAME"
)

// Term is one canonical example value and the deployment value that
// replaces it.
type Term struct {
	// Canonical is the string as it appears in the pages.
	Canonical string
	// Key names the value that replaces it.
	Key Key
}

// Vocabulary lists the canonical example values, longest match first: a
// value that contains another comes before it.
var Vocabulary = []Term{
	{Canonical: "https://iri.example.org/issuer", Key: KeyIssuerURL},
	{Canonical: "https://iri.example.org", Key: KeyPublicURL},
	{Canonical: "ap.example.org", Key: KeyScheddHost},
	{Canonical: "Example Facility", Key: KeyFacilityName},
}

// Replacer returns a replacer that puts the given values in place of the
// canonical example values. A key missing from values, or mapped to "",
// leaves its canonical value as it is. A trailing slash on a URL value is
// dropped.
func Replacer(values map[Key]string) *strings.Replacer {
	var pairs []string
	for _, t := range Vocabulary {
		v := values[t.Key]
		if t.Key == KeyIssuerURL || t.Key == KeyPublicURL {
			v = strings.TrimRight(v, "/")
		}
		if v == "" {
			continue
		}
		pairs = append(pairs, t.Canonical, v)
	}
	// At one position strings.Replacer tries the pairs in order, so the
	// longest-first order of Vocabulary decides overlapping matches.
	return strings.NewReplacer(pairs...)
}
