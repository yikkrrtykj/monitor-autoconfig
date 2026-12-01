package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// Fixture is a synthetic, isolated data set (fixtures/v2/demo). Times are
// offsets in seconds relative to the load time.
type Fixture struct {
	Quality   string `json:"quality"`
	Workspace struct {
		ID       string             `json:"id"`
		Name     string             `json:"name"`
		Settings workspace.Settings `json:"settings"`
	} `json:"workspace"`
	Devices []struct {
		Ref         string               `json:"ref"`
		Offset      int                  `json:"offset_seconds"`
		Observation identity.Observation `json:"observation"`
	} `json:"devices"`
	Links []struct {
		Offset        int    `json:"offset_seconds"`
		Source        string `json:"source"`
		LocalRef      string `json:"local_ref"`
		LocalPort     string `json:"local_port"`
		RemoteChassis string `json:"remote_chassis_id"`
		RemotePort    string `json:"remote_port"`
		HoldSeconds   int    `json:"hold_seconds"`
	} `json:"links"`
	Runs []struct {
		Source string `json:"source"`
		Offset int    `json:"offset_seconds"`
		Error  string `json:"error"`
		States []struct {
			Category string `json:"category"`
			Ref      string `json:"ref"`
			Target   string `json:"target"`
			State    string `json:"state"`
		} `json:"states"`
	} `json:"runs"`
}

// LoadFixture loads a synthetic fixture into a new Workspace. It refuses
// anything not marked synthetic so no production data is loaded this way.
func (a *App) LoadFixture(ctx context.Context, raw []byte, now time.Time) (string, error) {
	var f Fixture
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return "", apperr.Wrap(apperr.CodeBadRequest, "invalid fixture", err)
	}
	if f.Quality != "synthetic" {
		return "", apperr.New(apperr.CodeBadRequest, "only synthetic fixtures may be loaded")
	}
	if _, err := a.Workspaces.Create(ctx, f.Workspace.ID, f.Workspace.Name, f.Workspace.Settings, "fixture", "fixture", now); err != nil {
		return "", err
	}
	at := func(offset int) time.Time { return now.Add(time.Duration(offset) * time.Second) }
	refs := map[string]string{}
	for _, d := range f.Devices {
		d.Observation.ObservedAt = at(d.Offset)
		res, err := a.Inventory.Ingest(ctx, f.Workspace.ID, d.Observation)
		if err != nil {
			return "", fmt.Errorf("device %s: %w", d.Ref, err)
		}
		if res.Decision.DeviceID != "" {
			refs[d.Ref] = res.Decision.DeviceID
		}
	}
	for _, l := range f.Links {
		if _, err := a.Inventory.IngestLink(ctx, f.Workspace.ID, inventory.LinkObservation{ObservedAt: at(l.Offset), Source: l.Source,
			LocalDeviceID: refs[l.LocalRef], LocalPort: l.LocalPort, RemoteChassisID: l.RemoteChassis, RemotePort: l.RemotePort,
			HoldTime: time.Duration(l.HoldSeconds) * time.Second}); err != nil {
			return "", err
		}
	}
	rec := snapshot.NewRecorder(a.Store)
	for _, run := range f.Runs {
		var states []snapshot.TargetState
		for _, s := range run.States {
			target := s.Target
			if s.Ref != "" {
				target = refs[s.Ref]
				if target == "" {
					return "", fmt.Errorf("run references unresolved device %q", s.Ref)
				}
			}
			states = append(states, snapshot.TargetState{Category: s.Category, TargetID: target, State: s.State})
		}
		if err := rec.RecordRun(ctx, f.Workspace.ID, run.Source, at(run.Offset), run.Error, states); err != nil {
			return "", err
		}
	}
	if a.Snapshots != nil {
		if _, err := a.Snapshots.Refresh(ctx, f.Workspace.ID); err != nil {
			return "", fmt.Errorf("publish snapshot: %w", err)
		}
	}
	return f.Workspace.ID, nil
}
