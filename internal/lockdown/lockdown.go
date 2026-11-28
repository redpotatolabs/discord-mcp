// Package lockdown turns a guild read-only in one step and puts it back.
//
// Lock writes channel-level permission overwrites that deny posting, reactions,
// threads and voice to everyone except the kept users and roles. Before it
// changes anything it saves every channel's current overwrites to a snapshot
// file; unlock restores from that file and checks the result.
//
// Roles with the Administrator permission, and the guild owner, bypass channel
// overwrites in Discord. Lock reports such roles but cannot restrict them.
package lockdown

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redpotatolabs/discord-mcp/internal/discord"
)

// Permission bits denied while locked.
var lockedBits = []uint{
	6,  // ADD_REACTIONS
	9,  // STREAM
	11, // SEND_MESSAGES
	20, // CONNECT
	21, // SPEAK
	31, // USE_APPLICATION_COMMANDS
	32, // REQUEST_TO_SPEAK
	35, // CREATE_PUBLIC_THREADS
	36, // CREATE_PRIVATE_THREADS
	38, // SEND_MESSAGES_IN_THREADS
	39, // USE_EMBEDDED_ACTIVITIES
	42, // USE_SOUNDBOARD
	46, // SEND_VOICE_MESSAGES
	49, // SEND_POLLS
}

const administrator = uint64(1) << 3

// Mask is the set of permission bits that lock denies.
func Mask() uint64 {
	var m uint64
	for _, b := range lockedBits {
		m |= 1 << b
	}
	return m
}

// Doer is the part of the Discord client that lockdown needs.
type Doer interface {
	Do(ctx context.Context, r discord.Request) (json.RawMessage, error)
}

// Overwrite is one permission overwrite of a channel.
type Overwrite struct {
	ID    string `json:"id"`
	Type  int    `json:"type"` // 0 role, 1 member
	Allow string `json:"allow"`
	Deny  string `json:"deny"`
}

// Channel is a guild channel as far as lockdown cares.
type Channel struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Type       int         `json:"type"`
	ParentID   string      `json:"parent_id,omitempty"`
	Overwrites []Overwrite `json:"permission_overwrites"`
}

// Snapshot is the saved state that unlock restores.
type Snapshot struct {
	Version  int       `json:"version"`
	Guild    string    `json:"guild_id"`
	Created  time.Time `json:"created"`
	KeepUser []string  `json:"keep_users"`
	KeepRole []string  `json:"keep_roles"`
	Scope    []string  `json:"only_categories,omitempty"`
	Channels []Channel `json:"channels"`
}

// Options select what a run does.
type Options struct {
	Guild     string
	KeepUsers []string // members that stay able to post
	KeepRoles []string // roles that stay able to post
	// Categories limits the run to these categories and their children;
	// empty means every channel of the guild.
	Categories []string
	// StateDir holds the snapshot file. It must be durable (not /tmp).
	StateDir string
	DryRun   bool
}

// Result describes what a run did or, for a dry run, would do.
type Result struct {
	SnapshotPath string
	Changed      []string // channel IDs changed (or that would be)
	Skipped      []string // unlock: channels already as saved
	Failed       []string // "channel: reason"
	Missing      []string // unlock: channels deleted since the snapshot
	New          []string // unlock: channels created since the snapshot
	AdminRoles   []string // roles that bypass overwrites
	Locked       bool     // status: a snapshot exists
	Created      time.Time
	Differing    int // status: channels whose overwrites differ from the snapshot
}

func (o Options) path() string {
	return filepath.Join(o.StateDir, "lockdown-"+o.Guild+".json")
}

func (o Options) validate() error {
	if !discord.IsSnowflake(o.Guild) {
		return errors.New("guild must be a numeric ID")
	}
	if o.StateDir == "" {
		return errors.New("state directory is required")
	}
	for _, id := range append(append([]string{}, o.KeepUsers...), o.KeepRoles...) {
		if !discord.IsSnowflake(id) {
			return fmt.Errorf("%q is not a numeric ID", id)
		}
	}
	for _, id := range o.KeepRoles {
		if id == o.Guild {
			return errors.New("@everyone cannot be a kept role")
		}
	}
	return nil
}

// Lock saves the current overwrites, then makes the guild read-only.
func Lock(ctx context.Context, d Doer, o Options) (*Result, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	if len(o.KeepUsers)+len(o.KeepRoles) == 0 {
		return nil, errors.New("refusing to lock: name at least one user or role to keep able to post")
	}
	res := &Result{SnapshotPath: o.path()}
	if _, err := os.Stat(res.SnapshotPath); err == nil {
		return res, fmt.Errorf("already locked: snapshot %s exists; run unlock first", res.SnapshotPath)
	}

	channels, err := listChannels(ctx, d, o)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, errors.New("no channels in scope")
	}
	res.AdminRoles, err = checkRolesAndMembers(ctx, d, o)
	if err != nil {
		return nil, err
	}

	plan := make(map[string][]Overwrite, len(channels))
	for _, c := range channels {
		plan[c.ID] = lockOverwrites(o.Guild, c.Overwrites, o.KeepUsers, o.KeepRoles)
		res.Changed = append(res.Changed, c.ID)
	}
	if o.DryRun {
		return res, nil
	}

	snap := Snapshot{Version: 1, Guild: o.Guild, Created: time.Now().UTC(), KeepUser: o.KeepUsers, KeepRole: o.KeepRoles, Scope: o.Categories, Channels: channels}
	if err := writeSnapshot(res.SnapshotPath, snap); err != nil {
		return nil, fmt.Errorf("save snapshot (nothing was changed): %w", err)
	}
	res.Created = snap.Created

	res.Changed = nil
	for _, c := range channels {
		if err := patchOverwrites(ctx, d, c.ID, plan[c.ID], "Emergency lockdown (discord-mcp)"); err != nil {
			res.Failed = append(res.Failed, c.ID+": "+err.Error())
			continue
		}
		res.Changed = append(res.Changed, c.ID)
	}
	if len(res.Changed) == 0 {
		// Nothing changed, so the snapshot has nothing to restore and would only block a retry.
		_ = os.Remove(res.SnapshotPath)
		return res, errors.New("no channel could be changed; snapshot removed")
	}
	return res, nil
}

// Unlock restores every channel from the snapshot and verifies the result.
func Unlock(ctx context.Context, d Doer, o Options) (*Result, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	res := &Result{SnapshotPath: o.path()}
	snap, err := readSnapshot(res.SnapshotPath)
	if err != nil {
		return nil, err
	}
	if snap.Guild != o.Guild {
		return nil, fmt.Errorf("snapshot is for guild %s, not %s", snap.Guild, o.Guild)
	}
	res.Created = snap.Created

	saved := map[string]bool{}
	for _, c := range snap.Channels {
		saved[c.ID] = true
		cur, err := getChannel(ctx, d, c.ID)
		if err != nil {
			var ae *discord.APIError
			if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
				res.Missing = append(res.Missing, c.ID)
				continue
			}
			res.Failed = append(res.Failed, c.ID+": "+err.Error())
			continue
		}
		if sameOverwrites(cur.Overwrites, c.Overwrites) {
			res.Skipped = append(res.Skipped, c.ID)
			continue
		}
		if o.DryRun {
			res.Changed = append(res.Changed, c.ID)
			continue
		}
		if err := patchOverwrites(ctx, d, c.ID, c.Overwrites, "Lockdown lifted (discord-mcp)"); err != nil {
			res.Failed = append(res.Failed, c.ID+": "+err.Error())
			continue
		}
		after, err := getChannel(ctx, d, c.ID)
		if err != nil || !sameOverwrites(after.Overwrites, c.Overwrites) {
			res.Failed = append(res.Failed, c.ID+": overwrites differ from the snapshot after restore")
			continue
		}
		res.Changed = append(res.Changed, c.ID)
	}

	if now, err := listChannels(ctx, d, Options{Guild: o.Guild, Categories: snap.Scope}); err == nil {
		for _, c := range now {
			if !saved[c.ID] {
				res.New = append(res.New, c.ID)
			}
		}
	}

	if o.DryRun || len(res.Failed) > 0 {
		return res, nil
	}
	archive := strings.TrimSuffix(res.SnapshotPath, ".json") + ".restored-" + time.Now().UTC().Format("20060102T150405Z") + ".json"
	if err := os.Rename(res.SnapshotPath, archive); err != nil {
		return res, fmt.Errorf("channels restored, but the snapshot could not be archived: %w", err)
	}
	res.SnapshotPath = archive
	return res, nil
}

// Status reports whether a snapshot exists and how many channels differ from it.
func Status(ctx context.Context, d Doer, o Options) (*Result, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	res := &Result{SnapshotPath: o.path()}
	snap, err := readSnapshot(res.SnapshotPath)
	if errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	res.Locked = true
	res.Created = snap.Created
	for _, c := range snap.Channels {
		cur, err := getChannel(ctx, d, c.ID)
		if err != nil {
			res.Failed = append(res.Failed, c.ID+": "+err.Error())
			continue
		}
		if !sameOverwrites(cur.Overwrites, c.Overwrites) {
			res.Differing++
		}
	}
	return res, nil
}

// lockOverwrites returns the overwrites that make a channel read-only for
// everyone but the kept users and roles.
func lockOverwrites(guild string, existing []Overwrite, keepUsers, keepRoles []string) []Overwrite {
	mask := Mask()
	out := make([]Overwrite, 0, len(existing)+1+len(keepUsers)+len(keepRoles))
	have := map[string]bool{}
	for _, ow := range existing {
		have[key(ow.ID, ow.Type)] = true
		allow, deny := bits(ow.Allow), bits(ow.Deny)
		if (ow.Type == 1 && slices.Contains(keepUsers, ow.ID)) || (ow.Type == 0 && slices.Contains(keepRoles, ow.ID)) {
			allow |= mask
			deny &^= mask
		} else {
			deny |= mask
			allow &^= mask
		}
		out = append(out, Overwrite{ID: ow.ID, Type: ow.Type, Allow: u(allow), Deny: u(deny)})
	}
	if !have[key(guild, 0)] {
		out = append(out, Overwrite{ID: guild, Type: 0, Allow: "0", Deny: u(mask)})
	}
	for _, id := range keepRoles {
		if !have[key(id, 0)] {
			out = append(out, Overwrite{ID: id, Type: 0, Allow: u(mask), Deny: "0"})
		}
	}
	for _, id := range keepUsers {
		if !have[key(id, 1)] {
			out = append(out, Overwrite{ID: id, Type: 1, Allow: u(mask), Deny: "0"})
		}
	}
	return out
}

func listChannels(ctx context.Context, d Doer, o Options) ([]Channel, error) {
	raw, err := d.Do(ctx, discord.Request{Method: http.MethodGet, Path: "/guilds/" + o.Guild + "/channels"})
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	var all []Channel
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("decode channels: %w", err)
	}
	if len(o.Categories) == 0 {
		return all, nil
	}
	in := map[string]bool{}
	for _, c := range o.Categories {
		in[c] = true
	}
	var out []Channel
	for _, c := range all {
		if in[c.ID] || in[c.ParentID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// checkRolesAndMembers verifies the kept roles and users exist and returns the
// roles that have Administrator, which overwrites cannot restrict.
func checkRolesAndMembers(ctx context.Context, d Doer, o Options) ([]string, error) {
	raw, err := d.Do(ctx, discord.Request{Method: http.MethodGet, Path: "/guilds/" + o.Guild + "/roles"})
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	var roles []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Permissions string `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &roles); err != nil {
		return nil, fmt.Errorf("decode roles: %w", err)
	}
	known := map[string]bool{}
	var admins []string
	for _, r := range roles {
		known[r.ID] = true
		if bits(r.Permissions)&administrator != 0 {
			admins = append(admins, r.Name+" ("+r.ID+")")
		}
	}
	for _, id := range o.KeepRoles {
		if !known[id] {
			return nil, fmt.Errorf("kept role %s does not exist in the guild", id)
		}
	}
	for _, id := range o.KeepUsers {
		if _, err := d.Do(ctx, discord.Request{Method: http.MethodGet, Path: "/guilds/" + o.Guild + "/members/" + id}); err != nil {
			return nil, fmt.Errorf("kept user %s: %w", id, err)
		}
	}
	sort.Strings(admins)
	return admins, nil
}

func getChannel(ctx context.Context, d Doer, id string) (*Channel, error) {
	raw, err := d.Do(ctx, discord.Request{Method: http.MethodGet, Path: "/channels/" + id})
	if err != nil {
		return nil, err
	}
	var c Channel
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func patchOverwrites(ctx context.Context, d Doer, id string, ows []Overwrite, reason string) error {
	if ows == nil {
		ows = []Overwrite{}
	}
	_, err := d.Do(ctx, discord.Request{
		Method: http.MethodPatch,
		Path:   "/channels/" + id,
		Body:   map[string]any{"permission_overwrites": ows},
		Reason: reason,
	})
	return err
}

func writeSnapshot(path string, s Snapshot) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func readSnapshot(path string) (*Snapshot, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read snapshot %s: %w", path, err)
	}
	var s Snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("decode snapshot %s: %w", path, err)
	}
	if s.Version != 1 {
		return nil, fmt.Errorf("snapshot %s has unsupported version %d", path, s.Version)
	}
	return &s, nil
}

// sameOverwrites compares two overwrite lists ignoring order and number format.
func sameOverwrites(a, b []Overwrite) bool {
	norm := func(l []Overwrite) map[string][2]uint64 {
		m := make(map[string][2]uint64, len(l))
		for _, ow := range l {
			m[key(ow.ID, ow.Type)] = [2]uint64{bits(ow.Allow), bits(ow.Deny)}
		}
		return m
	}
	ma, mb := norm(a), norm(b)
	if len(ma) != len(mb) {
		return false
	}
	for k, v := range ma {
		if w, ok := mb[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func key(id string, typ int) string { return strconv.Itoa(typ) + ":" + id }

func bits(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}

func u(v uint64) string { return strconv.FormatUint(v, 10) }
