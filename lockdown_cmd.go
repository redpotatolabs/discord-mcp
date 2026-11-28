package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/redpotatolabs/discord-mcp/internal/config"
	"github.com/redpotatolabs/discord-mcp/internal/discord"
	"github.com/redpotatolabs/discord-mcp/internal/lockdown"
)

const lockdownUsage = `usage: discord-mcp lockdown <lock|unlock|status> [flags]

  -guild ID          guild to act on (default: DISCORD_GUILD_ID)
  -keep-user IDs     comma-separated users that stay able to post (lock)
  -keep-role IDs     comma-separated roles that stay able to post (lock)
  -category IDs      comma-separated categories; limits the run to them and their channels
  -state-dir DIR     where the snapshot is kept (default: <user config dir>/discord-mcp/lockdown)
  -dry-run           show what would change and change nothing

lock saves every channel's permission overwrites to the snapshot, then denies
sending, reactions, threads and voice to everyone except the kept users and
roles. unlock restores from the snapshot and verifies it. Roles with the
Administrator permission and the guild owner bypass overwrites and stay able to post.`

// runLockdown is the "lockdown" subcommand. It returns the process exit code.
func runLockdown(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprintln(stderr, lockdownUsage)
		return 2
	}
	action := args[0]
	fs := flag.NewFlagSet("lockdown", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var guild, keepUsers, keepRoles, categories, stateDir string
	var dry bool
	fs.StringVar(&guild, "guild", "", "")
	fs.StringVar(&keepUsers, "keep-user", "", "")
	fs.StringVar(&keepRoles, "keep-role", "", "")
	fs.StringVar(&categories, "category", "", "")
	fs.StringVar(&stateDir, "state-dir", "", "")
	fs.BoolVar(&dry, "dry-run", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if err := lockdownRun(action, guild, keepUsers, keepRoles, categories, stateDir, dry, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "lockdown %s: %v\n", action, err)
		return 1
	}
	return 0
}

func lockdownRun(action, guild, keepUsers, keepRoles, categories, stateDir string, dry bool, out io.Writer) error {
	if !slices.Contains([]string{"lock", "unlock", "status"}, action) {
		return fmt.Errorf("unknown action %q (use lock, unlock or status)", action)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if guild == "" {
		guild = cfg.DefaultGuild
	}
	if guild == "" {
		return errors.New("no guild: pass -guild or set DISCORD_GUILD_ID")
	}
	if len(cfg.AllowedGuilds) > 0 && !slices.Contains(cfg.AllowedGuilds, guild) {
		return fmt.Errorf("guild %s is not in DISCORD_ALLOWED_GUILD_IDS", guild)
	}
	if stateDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("find a durable state directory (pass -state-dir): %w", err)
		}
		stateDir = filepath.Join(dir, "discord-mcp", "lockdown")
	}
	client, err := discord.New(cfg.Token, cfg.BaseURL)
	if err != nil {
		return err
	}
	o := lockdown.Options{
		Guild:      guild,
		KeepUsers:  splitIDs(keepUsers),
		KeepRoles:  splitIDs(keepRoles),
		Categories: splitIDs(categories),
		StateDir:   stateDir,
		DryRun:     dry,
	}
	ctx := context.Background()

	var res *lockdown.Result
	switch action {
	case "lock":
		res, err = lockdown.Lock(ctx, client, o)
	case "unlock":
		res, err = lockdown.Unlock(ctx, client, o)
	default:
		res, err = lockdown.Status(ctx, client, o)
	}
	if res != nil {
		printResult(out, action, dry, res)
	}
	if err != nil {
		return err
	}
	if len(res.Failed) > 0 {
		return fmt.Errorf("%d channel(s) failed", len(res.Failed))
	}
	return nil
}

func printResult(w io.Writer, action string, dry bool, r *lockdown.Result) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }
	prefix := ""
	if dry {
		prefix = "[dry run] "
	}
	switch action {
	case "status":
		if !r.Locked {
			p("not locked: no snapshot at %s", r.SnapshotPath)
			return
		}
		p("locked since %s; snapshot %s; %d channel(s) differ from the snapshot", r.Created.Format("2006-01-02 15:04 MST"), r.SnapshotPath, r.Differing)
	case "lock":
		p("%schannels %s: %d", prefix, map[bool]string{true: "to change", false: "locked"}[dry], len(r.Changed))
		if !dry && r.SnapshotPath != "" {
			p("snapshot: %s", r.SnapshotPath)
		}
		if len(r.AdminRoles) > 0 {
			p("roles with Administrator (overwrites cannot restrict them): %s", strings.Join(r.AdminRoles, ", "))
		}
	case "unlock":
		p("%srestored: %d, already as saved: %d, deleted since the snapshot: %d", prefix, len(r.Changed), len(r.Skipped), len(r.Missing))
		if len(r.New) > 0 {
			p("channels created after the snapshot (left as they are): %s", strings.Join(r.New, ", "))
		}
		p("snapshot: %s", r.SnapshotPath)
	}
	for _, f := range r.Failed {
		p("failed: %s", f)
	}
}

func splitIDs(s string) []string {
	var out []string
	for id := range strings.SplitSeq(s, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}
