package eventbot

// arena_client_scanner.go — the calls behind the bot's controller-pass and
// "Control app" screens (spec 69, MA-12). The rules live in arena-api
// (hscannerapp): the bot only shows them. The pass answers carry the closing
// fields (state, closed_at, upload_until) once the server has them; the bot
// reads them when they are there and never needs them.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// ScannerPass is a controller pass as the bot reads it.
type ScannerPass struct {
	openapi.ScannerPass
	State       *string    `json:"state,omitempty"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	UploadUntil *time.Time `json:"upload_until,omitempty"`
}

// ScannerPassCreated is the answer of a new pass: the pass and its link.
type ScannerPassCreated struct {
	Pass    ScannerPass                `json:"pass"`
	Pairing openapi.ScannerPairingLink `json:"pairing"`
}

// ScannerPassCreate is the body of a new pass. The window is never sent: the
// server works out the default from the dates.
type ScannerPassCreate struct {
	Label      string
	Sessions   []ScannerPassDate
	MaxDevices int
}

// ScannerPassDate is one date of a pass in a request. No TierIDs and no
// SectorKeys means EVERY category of the date.
type ScannerPassDate struct {
	SessionID     uuid.UUID   `json:"session_id"`
	TierIDs       []uuid.UUID `json:"tier_ids,omitempty"`
	PlanVersionID *uuid.UUID  `json:"plan_version_id,omitempty"`
	SectorKeys    []string    `json:"sector_keys,omitempty"`
}

// PlanSection is a section of a seating plan version.
type PlanSection struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

func scannerBase(orgID uuid.UUID) string {
	return "/v1/organizations/" + orgID.String() + "/scanner"
}

func scannerPassPath(orgID, passID uuid.UUID) string {
	return scannerBase(orgID) + "/passes/" + passID.String()
}

// ListScannerPasses lists the passes of the organization, newest first; a
// non-nil eventID keeps the passes that have a date of that event.
func (c *ArenaClient) ListScannerPasses(ctx context.Context, jwt string, orgID uuid.UUID, eventID *uuid.UUID) ([]ScannerPass, error) {
	passes, _, err := c.ScannerPassPage(ctx, jwt, orgID, eventID)
	return passes, err
}

// ScannerPassPage is ListScannerPasses with the server's word on whether a
// pass may be limited by sectors.
func (c *ArenaClient) ScannerPassPage(ctx context.Context, jwt string, orgID uuid.UUID, eventID *uuid.UUID) ([]ScannerPass, bool, error) {
	path := scannerBase(orgID) + "/passes"
	if eventID != nil {
		path += "?" + url.Values{"event_id": {eventID.String()}}.Encode()
	}
	var out struct {
		Passes         []ScannerPass `json:"passes"`
		SectorsEnabled bool          `json:"sectors_enabled"`
	}
	err := c.do(ctx, http.MethodGet, path, jwt, nil, &out)
	return out.Passes, out.SectorsEnabled, err
}

// ScannerPrivacy reads or explicitly sets privacy for the event.
func (c *ArenaClient) ScannerPrivacy(ctx context.Context, jwt string, org, event uuid.UUID, set *bool) (bool, error) {
	method := http.MethodGet
	var body any
	if set != nil {
		method = http.MethodPut
		body = map[string]bool{"enabled": *set}
	}
	var out struct {
		Enabled *bool `json:"enabled"`
	}
	err := c.do(ctx, method, scannerBase(org)+"/events/"+event.String()+"/privacy", jwt, body, &out)
	if err != nil {
		return false, err
	}
	if out.Enabled == nil {
		return false, fmt.Errorf("missing scanner privacy policy")
	}
	return *out.Enabled, nil
}

// PlanSections finds the seating plan version among the plans of the venue and
// returns its sections. found is false when the version is not among them.
func (c *ArenaClient) PlanSections(ctx context.Context, jwt string, venueID, versionID uuid.UUID) ([]PlanSection, bool, error) {
	var plans struct {
		Plans []struct {
			ID uuid.UUID `json:"id"`
		} `json:"seating_plans"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/venues/"+venueID.String()+"/seating-plans", jwt, nil, &plans); err != nil {
		return nil, false, err
	}
	for _, p := range plans.Plans {
		var versions struct {
			Versions []struct {
				ID       uuid.UUID `json:"id"`
				Geometry struct {
					Sections []PlanSection `json:"sections"`
				} `json:"geometry"`
			} `json:"seating_plan_versions"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/seating-plans/"+p.ID.String()+"/versions", jwt, nil, &versions); err != nil {
			return nil, false, err
		}
		for _, v := range versions.Versions {
			if v.ID == versionID {
				return v.Geometry.Sections, true, nil
			}
		}
	}
	return nil, false, nil
}

// GetScannerPass reads one pass.
func (c *ArenaClient) GetScannerPass(ctx context.Context, jwt string, orgID, passID uuid.UUID) (ScannerPass, error) {
	var out ScannerPass
	err := c.do(ctx, http.MethodGet, scannerPassPath(orgID, passID), jwt, nil, &out)
	return out, err
}

// CreateScannerPass makes a pass and returns it with its pairing link.
func (c *ArenaClient) CreateScannerPass(ctx context.Context, jwt string, orgID uuid.UUID, in ScannerPassCreate) (ScannerPassCreated, error) {
	body := map[string]any{"label": in.Label, "sessions": in.Sessions, "max_devices": in.MaxDevices}
	var out ScannerPassCreated
	err := c.do(ctx, http.MethodPost, scannerBase(orgID)+"/passes", jwt, body, &out)
	return out, err
}

// SetScannerPassDates replaces the dates of a pass, with their limits.
func (c *ArenaClient) SetScannerPassDates(ctx context.Context, jwt string, orgID, passID uuid.UUID, dates []ScannerPassDate) (ScannerPass, error) {
	var out ScannerPass
	err := c.do(ctx, http.MethodPatch, scannerPassPath(orgID, passID), jwt, map[string]any{"sessions": dates}, &out)
	return out, err
}

// ExtendScannerPass moves the end of the window of a pass.
func (c *ArenaClient) ExtendScannerPass(ctx context.Context, jwt string, orgID, passID uuid.UUID, until time.Time) (ScannerPass, error) {
	var out ScannerPass
	err := c.do(ctx, http.MethodPatch, scannerPassPath(orgID, passID), jwt, map[string]any{"valid_until": until.UTC()}, &out)
	return out, err
}

// RevokeScannerPass turns a pass off.
func (c *ArenaClient) RevokeScannerPass(ctx context.Context, jwt string, orgID, passID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, scannerPassPath(orgID, passID), jwt, nil, nil)
}

// LinkScannerPass makes a new link of a pass (the old one stops, and a turned-off
// pass is turned on again).
func (c *ArenaClient) LinkScannerPass(ctx context.Context, jwt string, orgID, passID uuid.UUID) (openapi.ScannerPairingLink, error) {
	var out openapi.ScannerPairingLink
	err := c.do(ctx, http.MethodPost, scannerPassPath(orgID, passID)+"/link", jwt, nil, &out)
	return out, err
}

// CreateScannerPairingCode makes the link and the code of the person's own phone.
func (c *ArenaClient) CreateScannerPairingCode(ctx context.Context, jwt string, orgID uuid.UUID) (openapi.ScannerPairingLink, error) {
	var out openapi.ScannerPairingLink
	err := c.do(ctx, http.MethodPost, scannerBase(orgID)+"/pairing-codes", jwt, nil, &out)
	return out, err
}

// ListScannerDevices lists the live devices the person may see.
func (c *ArenaClient) ListScannerDevices(ctx context.Context, jwt string, orgID uuid.UUID) ([]openapi.ScannerDevice, error) {
	var out openapi.ScannerDeviceList
	err := c.do(ctx, http.MethodGet, scannerBase(orgID)+"/devices", jwt, nil, &out)
	return out.Devices, err
}

// RevokeScannerDevice removes one device.
func (c *ArenaClient) RevokeScannerDevice(ctx context.Context, jwt string, orgID, deviceID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, scannerBase(orgID)+"/devices/"+deviceID.String(), jwt, nil, nil)
}
