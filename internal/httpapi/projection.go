package httpapi

import (
	"encoding/json"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Field-level projection (F-10). Every response carrying inventory data
// passes through one of these functions; handlers never serialise repository
// views directly. Identity values (serial, chassis id, any non-hostname
// evidence value, and the identity block of change events) are visible only
// to principals holding inventory.identity_values for the Workspace. Review
// observations (raw evidence) are never part of any response. Kiosk sessions
// only reach the bigscreen projection (route authorisation), which is built
// from aggregate counts only.

type projector struct {
	identityValues bool
}

func (s *Server) projector(rc *requestContext) projector {
	return projector{identityValues: rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws)}
}

// visibleWithoutIdentityValues lists evidence kinds whose values every reader
// of the inventory may see (operator-chosen names, not hardware identity).
var visibleWithoutIdentityValues = map[string]bool{"hostname": true}

func (p projector) device(d inventory.DeviceView) inventory.DeviceView {
	out := d
	out.Evidence = make([]inventory.EvidenceView, len(d.Evidence))
	for i, ev := range d.Evidence {
		if !p.identityValues && !visibleWithoutIdentityValues[ev.Kind] {
			ev.Value = nil
			ev.Scope = ""
		}
		out.Evidence[i] = ev
	}
	return out
}

func (p projector) devices(list []inventory.DeviceView) []inventory.DeviceView {
	out := make([]inventory.DeviceView, len(list))
	for i, d := range list {
		out[i] = p.device(d)
	}
	return out
}

func (p projector) events(list []inventory.EventView) []inventory.EventView {
	out := make([]inventory.EventView, len(list))
	for i, ev := range list {
		out[i] = ev
		if p.identityValues || len(ev.Detail) == 0 {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(ev.Detail, &detail); err != nil {
			// Not an object: nothing identity-bearing may pass unchecked.
			out[i].Detail = json.RawMessage(`{"redacted":true}`)
			continue
		}
		if _, has := detail[inventory.IdentityDetailKey]; has {
			delete(detail, inventory.IdentityDetailKey)
			detail["identity_redacted"] = true
			raw, _ := json.Marshal(detail)
			out[i].Detail = raw
		}
	}
	return out
}
