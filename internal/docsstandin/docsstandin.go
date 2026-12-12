// Package docsstandin stands in for the docs package (docs.FS and
// docs.Vocabulary) until it is merged; the web interface reads its pages
// through the same two names.
package docsstandin

import (
	"embed"
	"io/fs"
)

//go:embed using operating
var files embed.FS

// FS holds using/*.md and operating/*.md.
var FS fs.FS = files

// Term is one canonical example value the pages use.
type Term struct {
	// Example is the value as written in the pages.
	Example string
	// Meaning says what a deployment replaces it with.
	Meaning string
}

// Vocabulary lists the canonical example values.
var Vocabulary = []Term{
	{"https://iri.example.org/issuer", "the issuer URL (IRI_ISSUER_URL; REMOTE topology only)"},
	{"https://iri.example.org", "IRI_PUBLIC_URL"},
	{"ap.example.org", "the schedd's host"},
	{"Example Facility", "IRI_FACILITY_NAME"},
}
