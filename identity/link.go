package identity

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/PelicanPlatform/classad/classad"
)

// Table is the htcondordb table the links are kept in, owned by the
// server's identity (HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER).
const Table = "iri_identity_links"

// How a link was proved (Link.Via).
const (
	ViaBrowser     = "browser"
	ViaToken       = "token"
	ViaAdmin       = "admin"
	ViaProvisioned = "provisioned"
)

// Link is one external identity linked to a local account.
type Link struct {
	// ID is random, shown to users, and names the link in the routes.
	ID      string `json:"id"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	// User is the local account the identity maps to.
	User string `json:"user"`
	// Provider is the IRI_AUTH_PROVIDERS entry the link was made through.
	Provider string `json:"provider"`
	// Via is ViaBrowser, ViaToken, ViaAdmin or ViaProvisioned.
	Via string `json:"via"`
	// LinkedAt is when the link was first made; VerifiedAt when the
	// identity was last proved (the proof's auth_time or iat).
	LinkedAt   time.Time `json:"linked_at"`
	VerifiedAt time.Time `json:"verified_at"`
	// ProofJti is the token proof's jti, "" for other proofs.
	ProofJti string `json:"-"`
	// LinkedBy is the account that made the link.
	LinkedBy string `json:"linked_by"`
	// Email and Name are the proof's display claims.
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
}

// Key is the link's key in the table: "<issuer> <subject>".
func Key(issuer, subject string) string { return issuer + " " + subject }

// Key is the link's key in the table.
func (l Link) Key() string { return Key(l.Issuer, l.Subject) }

// newID is 16 random bytes, hex.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

// ClassAd attributes of a link's ad.
const (
	adType         = "IriIdentityLink"
	attrMyType     = "MyType"
	attrLinkID     = "LinkId"
	attrIssuer     = "Issuer"
	attrSubject    = "Subject"
	attrUser       = "User"
	attrProvider   = "Provider"
	attrVia        = "Via"
	attrLinkedAt   = "LinkedAt"
	attrVerifiedAt = "VerifiedAt"
	attrProofJti   = "ProofJti"
	attrLinkedBy   = "LinkedBy"
	attrDisplay    = "Display"
)

// clean replaces control characters: htcondordb takes ads in the old
// ClassAd syntax, whose strings cannot carry a line break.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func encode(l Link) string {
	ad := classad.New()
	ad.InsertAttrString(attrMyType, adType)
	ad.InsertAttrString(attrLinkID, l.ID)
	ad.InsertAttrString(attrIssuer, clean(l.Issuer))
	ad.InsertAttrString(attrSubject, clean(l.Subject))
	ad.InsertAttrString(attrUser, l.User)
	ad.InsertAttrString(attrProvider, clean(l.Provider))
	ad.InsertAttrString(attrVia, l.Via)
	ad.InsertAttr(attrLinkedAt, l.LinkedAt.Unix())
	ad.InsertAttr(attrVerifiedAt, l.VerifiedAt.Unix())
	if l.ProofJti != "" {
		ad.InsertAttrString(attrProofJti, clean(l.ProofJti))
	}
	ad.InsertAttrString(attrLinkedBy, l.LinkedBy)
	if l.Email != "" || l.Name != "" {
		d := classad.New()
		if l.Email != "" {
			d.InsertAttrString("email", clean(l.Email))
		}
		if l.Name != "" {
			d.InsertAttrString("name", clean(l.Name))
		}
		ad.InsertAttrClassAd(attrDisplay, d)
	}
	return ad.MarshalOld()
}

func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}

func decode(text string) (Link, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Link{}, err
	}
	str := func(a string) string { s, _ := ad.EvaluateAttrString(a); return s }
	num := func(a string) time.Time {
		n, ok := ad.EvaluateAttrInt(a)
		if !ok || n <= 0 {
			return time.Time{}
		}
		return time.Unix(n, 0).UTC()
	}
	l := Link{
		ID: str(attrLinkID), Issuer: str(attrIssuer), Subject: str(attrSubject), User: str(attrUser),
		Provider: str(attrProvider), Via: str(attrVia), LinkedAt: num(attrLinkedAt), VerifiedAt: num(attrVerifiedAt),
		ProofJti: str(attrProofJti), LinkedBy: str(attrLinkedBy),
	}
	if d, err := ad.EvaluateAttr(attrDisplay).ClassAdValue(); err == nil && d != nil {
		l.Email, _ = d.EvaluateAttrString("email")
		l.Name, _ = d.EvaluateAttrString("name")
	}
	if l.Issuer == "" || l.Subject == "" || l.User == "" {
		return Link{}, fmt.Errorf("identity: a link ad without Issuer, Subject or User")
	}
	return l, nil
}
