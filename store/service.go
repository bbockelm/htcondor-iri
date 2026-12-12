package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

// ServiceTable holds the service mode and the resource status overrides:
// one ad under the key "mode", and one per overridden resource under
// "override:<resource id>". It is owned by the server's identity
// (HTCONDORDB_TABLE_IRI_SERVICE_OWNER), as the incident tables are.
const ServiceTable = "iri_service"

// Service modes.
const (
	ModeNormal      = "normal"
	ModeReadOnly    = "read-only"
	ModeMaintenance = "maintenance"
)

// Modes lists the service modes.
var Modes = []string{ModeNormal, ModeReadOnly, ModeMaintenance}

const (
	modeKey        = "mode"
	overridePrefix = "override:"

	modeAdType     = "IriServiceMode"
	overrideAdType = "IriStatusOverride"

	attrMode    = "Mode"
	attrMessage = "Message"
	attrUntil   = "Until"
	attrSince   = "Since"
	attrSetBy   = "SetBy"
	attrReason  = "Reason"
)

// Mode is the stored service mode. The zero value, or a table with no
// mode ad, is normal.
type Mode struct {
	Mode    string     `json:"mode"`
	Message string     `json:"message"`
	Until   *time.Time `json:"until"`
	// Since is when the mode was set; zero for a mode never set.
	Since time.Time `json:"since"`
	// SetBy is who set it, for operators: the account the CLI ran as, or
	// the API caller's local account.
	SetBy string `json:"set_by,omitempty"`
	// IncidentID is the incident a maintenance mode opened.
	IncidentID string `json:"incident_id,omitempty"`
}

// Override fixes a resource's current status.
type Override struct {
	ResourceID string     `json:"resource_id"`
	Status     api.Status `json:"status"`
	Reason     string     `json:"reason"`
	Since      time.Time  `json:"since"`
	SetBy      string     `json:"set_by,omitempty"`
}

// ServiceState is the whole service table.
type ServiceState struct {
	Mode      Mode
	Overrides []Override // by resource id
}

// Writer is a DB that also removes ads.
type Writer interface {
	DB
	// Write stores each ad of puts under its key and removes the ads
	// under deletes, in one transaction on table.
	Write(ctx context.Context, table string, puts map[string]string, deletes []string) error
}

// Swapper is a DB that replaces one ad only if it is still what the
// caller read.
type Swapper interface {
	DB
	// ReplaceIf stores text under key in table, in one transaction, if
	// match accepts the ad stored there now ("" and false when there is
	// none). It reports whether it wrote: false when match refused, or
	// when another writer changed the ad first.
	ReplaceIf(ctx context.Context, table, key string, match func(old string, exists bool) bool, text string) (bool, error)
}

// ReplaceMode stores m in place of the stored mode if the stored mode is
// still expect (same mode, since, until and incident; the zero normal mode
// when none is stored). It reports whether
// it wrote; of several processes replacing the same mode, one does.
func (s *Store) ReplaceMode(ctx context.Context, expect, m Mode) (bool, error) {
	if !slices.Contains(Modes, m.Mode) {
		return false, fmt.Errorf("invalid mode %q (one of %v)", m.Mode, Modes)
	}
	sw, ok := s.db.(Swapper)
	if !ok {
		return false, errors.New("this store cannot replace an ad conditionally")
	}
	return sw.ReplaceIf(ctx, ServiceTable, modeKey, func(old string, exists bool) bool {
		if !exists {
			// No mode stored: what ServiceState reads as normal.
			return expect.Mode == ModeNormal && expect.Since.IsZero() && expect.Until == nil && expect.IncidentID == ""
		}
		ad, err := parseAd(old)
		if err != nil || str(ad, attrMyType) != modeAdType {
			return false
		}
		return SameMode(decodeMode(ad), expect)
	}, encodeMode(m))
}

// SameMode reports whether a and b are the same setting of the mode:
// mode, since, until and incident.
func SameMode(a, b Mode) bool {
	sameUntil := (a.Until == nil) == (b.Until == nil) && (a.Until == nil || a.Until.Unix() == b.Until.Unix())
	return a.Mode == b.Mode && a.Since.Unix() == b.Since.Unix() && sameUntil && a.IncidentID == b.IncidentID
}

// ServiceState reads the mode and the overrides.
func (s *Store) ServiceState(ctx context.Context) (ServiceState, error) {
	rows, err := s.db.Query(ctx, ServiceTable, "true", maxRows)
	if err != nil {
		return ServiceState{}, fmt.Errorf("reading %s: %w", ServiceTable, err)
	}
	st := ServiceState{Mode: Mode{Mode: ModeNormal}}
	for _, r := range rows {
		ad, err := parseAd(r)
		if err != nil {
			return ServiceState{}, fmt.Errorf("reading %s: %w", ServiceTable, err)
		}
		switch str(ad, attrMyType) {
		case modeAdType:
			st.Mode = decodeMode(ad)
		case overrideAdType:
			o := decodeOverride(ad)
			if o.ResourceID != "" {
				st.Overrides = append(st.Overrides, o)
			}
		}
	}
	sort.Slice(st.Overrides, func(i, j int) bool { return st.Overrides[i].ResourceID < st.Overrides[j].ResourceID })
	return st, nil
}

// PutMode stores the mode.
func (s *Store) PutMode(ctx context.Context, m Mode) error {
	if !slices.Contains(Modes, m.Mode) {
		return fmt.Errorf("invalid mode %q (one of %v)", m.Mode, Modes)
	}
	return s.db.Put(ctx, ServiceTable, map[string]string{modeKey: encodeMode(m)})
}

// PutOverride stores o, replacing the resource's override.
func (s *Store) PutOverride(ctx context.Context, o Override) error {
	if o.ResourceID == "" || !slices.Contains(Statuses, o.Status) {
		return fmt.Errorf("invalid override: resource %q, status %q", o.ResourceID, o.Status)
	}
	return s.db.Put(ctx, ServiceTable, map[string]string{overridePrefix + o.ResourceID: encodeOverride(o)})
}

// DeleteOverride removes the resource's override; removing none is not
// an error.
func (s *Store) DeleteOverride(ctx context.Context, resourceID string) error {
	w, ok := s.db.(Writer)
	if !ok {
		return errors.New("this store cannot remove ads")
	}
	return w.Write(ctx, ServiceTable, nil, []string{overridePrefix + resourceID})
}

func encodeMode(m Mode) string {
	ad := classad.New()
	ad.InsertAttrString(attrMyType, modeAdType)
	ad.InsertAttrString(attrMode, m.Mode)
	ad.InsertAttrString(attrMessage, CleanText(m.Message))
	if m.Until != nil {
		ad.InsertAttr(attrUntil, m.Until.Unix())
	}
	ad.InsertAttr(attrSince, m.Since.Unix())
	ad.InsertAttrString(attrSetBy, CleanText(m.SetBy))
	if m.IncidentID != "" {
		ad.InsertAttrString(attrIncidentID, m.IncidentID)
	}
	return ad.MarshalOld()
}

func decodeMode(ad *classad.ClassAd) Mode {
	m := Mode{
		Mode:       str(ad, attrMode),
		Message:    str(ad, attrMessage),
		Since:      unix(ad, attrSince),
		SetBy:      str(ad, attrSetBy),
		IncidentID: str(ad, attrIncidentID),
	}
	if _, ok := ad.EvaluateAttrInt(attrUntil); ok {
		t := unix(ad, attrUntil)
		m.Until = &t
	}
	if !slices.Contains(Modes, m.Mode) {
		// A mode this version does not know refuses changes: the
		// cautious reading of a newer server's ad.
		m.Mode = ModeReadOnly
	}
	return m
}

func encodeOverride(o Override) string {
	ad := classad.New()
	ad.InsertAttrString(attrMyType, overrideAdType)
	ad.InsertAttrString(attrResourceID, o.ResourceID)
	ad.InsertAttrString(attrStatus, string(o.Status))
	ad.InsertAttrString(attrReason, CleanText(o.Reason))
	ad.InsertAttr(attrSince, o.Since.Unix())
	ad.InsertAttrString(attrSetBy, CleanText(o.SetBy))
	return ad.MarshalOld()
}

func decodeOverride(ad *classad.ClassAd) Override {
	return Override{
		ResourceID: str(ad, attrResourceID),
		Status:     api.Status(strings.ToLower(str(ad, attrStatus))),
		Reason:     str(ad, attrReason),
		Since:      unix(ad, attrSince),
		SetBy:      str(ad, attrSetBy),
	}
}
