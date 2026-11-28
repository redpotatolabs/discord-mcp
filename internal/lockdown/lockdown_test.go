package lockdown

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/redpotatolabs/discord-mcp/internal/discord"
)

const (
	guild    = "100000000000000001"
	roleMem  = "100000000000000002" // everyday role with a base Send Messages grant
	roleAdm  = "100000000000000003" // the kept admin role
	roleSup  = "100000000000000009" // role with the Administrator bit
	userKeep = "100000000000000004" // kept user
	userMem  = "100000000000000005" // ordinary member
	userAdm  = "100000000000000006" // holds the kept role
	userSpec = "100000000000000007" // ordinary member with a member overwrite allowing Send
	catA     = "200000000000000001"
	chText   = "200000000000000002" // no overwrites
	chOwn    = "200000000000000003" // role overwrite that allows Send
	chVoice  = "200000000000000004"
	chSpec   = "200000000000000005" // member overwrite that allows Send
	chOther  = "200000000000000006" // outside the category
)

const (
	bitSend    = uint64(1) << 11
	bitView    = uint64(1) << 10
	bitConnect = uint64(1) << 20
	bitSpeak   = uint64(1) << 21
)

type fake struct {
	mu       sync.Mutex
	channels map[string]*Channel
	order    []string
	patches  int
	failOn   string // channel ID whose PATCH returns 403
}

func newFake() *fake {
	f := &fake{channels: map[string]*Channel{}}
	add := func(c Channel) {
		cc := c
		f.channels[c.ID] = &cc
		f.order = append(f.order, c.ID)
	}
	add(Channel{ID: catA, Name: "scratch", Type: 4})
	add(Channel{ID: chText, Name: "plain", Type: 0, ParentID: catA})
	add(Channel{ID: chOwn, Name: "own", Type: 0, ParentID: catA, Overwrites: []Overwrite{
		{ID: roleMem, Type: 0, Allow: u(bitSend), Deny: "0"},
		{ID: guild, Type: 0, Allow: "0", Deny: u(uint64(1) << 6)},
	}})
	add(Channel{ID: chVoice, Name: "voice", Type: 2, ParentID: catA})
	add(Channel{ID: chSpec, Name: "special", Type: 0, ParentID: catA, Overwrites: []Overwrite{
		{ID: userSpec, Type: 1, Allow: u(bitSend), Deny: "0"},
	}})
	add(Channel{ID: chOther, Name: "elsewhere", Type: 0})
	return f
}

func (f *fake) server(t *testing.T) Doer {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/guilds/"+guild+"/channels":
			var l []*Channel
			for _, id := range f.order {
				if c, ok := f.channels[id]; ok {
					l = append(l, c)
				}
			}
			_ = json.NewEncoder(w).Encode(l)
		case r.Method == http.MethodGet && path == "/guilds/"+guild+"/roles":
			_, _ = w.Write([]byte(`[{"id":"` + guild + `","name":"@everyone","permissions":"` + u(bitView|bitConnect|bitSpeak) + `"},` +
				`{"id":"` + roleMem + `","name":"Member","permissions":"` + u(bitSend) + `"},` +
				`{"id":"` + roleAdm + `","name":"Admin","permissions":"0"},` +
				`{"id":"` + roleSup + `","name":"Super","permissions":"` + u(administrator) + `"}]`))
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/guilds/"+guild+"/members/"):
			if strings.HasSuffix(path, userKeep) || strings.HasSuffix(path, userAdm) {
				_, _ = w.Write([]byte(`{"user":{"id":"x"}}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Unknown Member"}`))
		case strings.HasPrefix(path, "/channels/"):
			id := strings.TrimPrefix(path, "/channels/")
			c, ok := f.channels[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Unknown Channel"}`))
				return
			}
			if r.Method == http.MethodPatch {
				if id == f.failOn {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"message":"Missing Permissions"}`))
					return
				}
				var body struct {
					Overwrites []Overwrite `json:"permission_overwrites"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				c.Overwrites = body.Overwrites
				f.patches++
			}
			_ = json.NewEncoder(w).Encode(c)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := discord.New("Bot abc.def", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// effective computes a member's permissions in a channel the way Discord does.
func effective(base map[string]uint64, memberRoles []string, userID string, ows []Overwrite) uint64 {
	perms := base[guild]
	for _, r := range memberRoles {
		perms |= base[r]
	}
	if perms&administrator != 0 {
		return ^uint64(0)
	}
	for _, ow := range ows {
		if ow.ID == guild && ow.Type == 0 {
			perms &^= bits(ow.Deny)
			perms |= bits(ow.Allow)
		}
	}
	var deny, allow uint64
	for _, ow := range ows {
		if ow.Type == 0 && ow.ID != guild && slices.Contains(memberRoles, ow.ID) {
			deny |= bits(ow.Deny)
			allow |= bits(ow.Allow)
		}
	}
	perms &^= deny
	perms |= allow
	for _, ow := range ows {
		if ow.Type == 1 && ow.ID == userID {
			perms &^= bits(ow.Deny)
			perms |= bits(ow.Allow)
		}
	}
	return perms
}

var baseRoles = map[string]uint64{
	guild:   bitView | bitConnect | bitSpeak,
	roleMem: bitSend,
	roleAdm: 0,
}

func opts(t *testing.T) Options {
	return Options{
		Guild:      guild,
		KeepUsers:  []string{userKeep},
		KeepRoles:  []string{roleAdm},
		Categories: []string{catA},
		StateDir:   filepath.Join(t.TempDir(), "state"),
	}
}

func TestLockUnlockRoundTrip(t *testing.T) {
	f := newFake()
	d := f.server(t)
	o := opts(t)
	ctx := context.Background()

	original := map[string][]Overwrite{}
	for id, c := range f.channels {
		original[id] = append([]Overwrite(nil), c.Overwrites...)
	}

	// Before: the ordinary member can post and join voice.
	if effective(baseRoles, []string{roleMem}, userMem, f.channels[chText].Overwrites)&bitSend == 0 {
		t.Fatal("setup: member should be able to send before the lock")
	}

	res, err := Lock(ctx, d, o)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	if len(res.Failed) != 0 || len(res.Changed) != 5 {
		t.Fatalf("lock result: changed %d failed %v", len(res.Changed), res.Failed)
	}
	if len(res.AdminRoles) != 1 || !strings.Contains(res.AdminRoles[0], "Super") {
		t.Errorf("admin roles = %v", res.AdminRoles)
	}
	if fi, err := os.Stat(res.SnapshotPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("snapshot missing or not private: %v %v", fi, err)
	}

	mask := Mask()
	for _, id := range []string{catA, chText, chOwn, chVoice, chSpec} {
		ows := f.channels[id].Overwrites
		for _, who := range []struct {
			name  string
			roles []string
			user  string
		}{
			{"member", []string{roleMem}, userMem},
			{"member with member overwrite", []string{roleMem}, userSpec},
			{"no role", nil, "100000000000000099"},
		} {
			if got := effective(baseRoles, who.roles, who.user, ows) & mask; got != 0 {
				t.Errorf("%s still has %b in %s", who.name, got, id)
			}
		}
		if got := effective(baseRoles, nil, userKeep, ows) & mask; got != mask {
			t.Errorf("kept user lost permissions in %s: %b", id, got)
		}
		if got := effective(baseRoles, []string{roleAdm}, userAdm, ows) & mask; got != mask {
			t.Errorf("kept role lost permissions in %s: %b", id, got)
		}
		// Viewing is not touched.
		if effective(baseRoles, []string{roleMem}, userMem, ows)&bitView == 0 {
			t.Errorf("member can no longer view %s", id)
		}
	}
	if !reflect.DeepEqual(f.channels[chOther].Overwrites, original[chOther]) {
		t.Error("a channel outside the scope was changed")
	}

	st, err := Status(ctx, d, o)
	if err != nil || !st.Locked || st.Differing != 5 {
		t.Errorf("status: %+v %v", st, err)
	}
	if _, err := Lock(ctx, d, o); err == nil || !strings.Contains(err.Error(), "already locked") {
		t.Errorf("second lock should be refused, got %v", err)
	}

	un, err := Unlock(ctx, d, o)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if len(un.Failed) != 0 || len(un.Changed) != 5 {
		t.Fatalf("unlock result: %+v", un)
	}
	for id, want := range original {
		if !sameOverwrites(f.channels[id].Overwrites, want) {
			t.Errorf("%s not restored: %+v want %+v", id, f.channels[id].Overwrites, want)
		}
	}
	if _, err := os.Stat(filepath.Join(o.StateDir, "lockdown-"+guild+".json")); !os.IsNotExist(err) {
		t.Error("snapshot should have been archived")
	}
	if matches, _ := filepath.Glob(filepath.Join(o.StateDir, "*.restored-*.json")); len(matches) != 1 {
		t.Errorf("archive = %v", matches)
	}
	if effective(baseRoles, []string{roleMem}, userMem, f.channels[chText].Overwrites)&bitSend == 0 {
		t.Error("member cannot send after unlock")
	}
	// Locking again works after an unlock.
	if _, err := Lock(ctx, d, o); err != nil {
		t.Errorf("relock: %v", err)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	f := newFake()
	d := f.server(t)
	o := opts(t)
	o.DryRun = true
	res, err := Lock(context.Background(), d, o)
	if err != nil || len(res.Changed) != 5 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if f.patches != 0 {
		t.Errorf("dry run sent %d patches", f.patches)
	}
	if _, err := os.Stat(res.SnapshotPath); !os.IsNotExist(err) {
		t.Error("dry run wrote a snapshot")
	}
}

func TestLockRefusals(t *testing.T) {
	f := newFake()
	d := f.server(t)
	ctx := context.Background()

	o := opts(t)
	o.KeepUsers, o.KeepRoles = nil, nil
	if _, err := Lock(ctx, d, o); err == nil {
		t.Error("lock with nobody kept must be refused")
	}
	o = opts(t)
	o.KeepUsers = []string{"100000000000000088"}
	if _, err := Lock(ctx, d, o); err == nil {
		t.Error("lock with an unknown kept user must be refused")
	}
	o = opts(t)
	o.KeepRoles = []string{guild}
	if _, err := Lock(ctx, d, o); err == nil {
		t.Error("@everyone cannot be kept")
	}
	if f.patches != 0 {
		t.Errorf("refused locks changed %d channels", f.patches)
	}
}

func TestPartialFailureKeepsSnapshotAndUnlockRestores(t *testing.T) {
	f := newFake()
	f.failOn = chVoice
	d := f.server(t)
	o := opts(t)
	ctx := context.Background()
	voiceBefore := append([]Overwrite(nil), f.channels[chVoice].Overwrites...)

	res, err := Lock(ctx, d, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || !strings.HasPrefix(res.Failed[0], chVoice) || len(res.Changed) != 4 {
		t.Fatalf("result: %+v", res)
	}
	f.failOn = ""
	un, err := Unlock(ctx, d, o)
	if err != nil || len(un.Failed) != 0 {
		t.Fatalf("unlock: %+v %v", un, err)
	}
	if len(un.Skipped) != 1 || !sameOverwrites(f.channels[chVoice].Overwrites, voiceBefore) {
		t.Errorf("voice channel handling wrong: %+v", un)
	}
}

func TestUnlockReportsMissingAndNewChannels(t *testing.T) {
	f := newFake()
	d := f.server(t)
	o := opts(t)
	ctx := context.Background()
	if _, err := Lock(ctx, d, o); err != nil {
		t.Fatal(err)
	}
	delete(f.channels, chText)
	f.channels["200000000000000077"] = &Channel{ID: "200000000000000077", Name: "later", Type: 0, ParentID: catA}
	f.order = append(f.order, "200000000000000077")

	un, err := Unlock(ctx, d, o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(un.Missing, []string{chText}) || !reflect.DeepEqual(un.New, []string{"200000000000000077"}) {
		t.Errorf("missing %v new %v", un.Missing, un.New)
	}
}

func TestLockOverwritesPreservesUnrelatedBits(t *testing.T) {
	other := uint64(1) << 13 // MANAGE_MESSAGES must stay as it was
	ows := lockOverwrites(guild, []Overwrite{{ID: roleMem, Type: 0, Allow: u(other | bitSend), Deny: "0"}}, []string{userKeep}, []string{roleAdm})
	m := map[string]Overwrite{}
	for _, ow := range ows {
		m[key(ow.ID, ow.Type)] = ow
	}
	got := m[key(roleMem, 0)]
	if bits(got.Allow) != other || bits(got.Deny)&bitSend == 0 {
		t.Errorf("role overwrite = %+v", got)
	}
	if _, ok := m[key(guild, 0)]; !ok {
		t.Error("@everyone overwrite missing")
	}
	if bits(m[key(userKeep, 1)].Allow) != Mask() || bits(m[key(roleAdm, 0)].Allow) != Mask() {
		t.Error("kept overwrites missing")
	}
}
