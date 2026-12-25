package transit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMaintainOnANearlyFullDisk(t *testing.T) {
	const stub = `#!/bin/sh
case "$0 $*" in
*/df*) printf 'Filesystem 1024-blocks Used Available Capacity Mounted\n/dev/x 20000000 1 %s 50%% /\n' "$FREE_KB" ;;
*pg_database_size*) echo 5000000 ;;
*pg_dump*) echo dump; exit "$DUMP_EXIT" ;;
*/shasum*) echo hash; exit "$HASH_EXIT" ;;
*prune) echo pruned >> "$LOG" ;;
esac
`
	const newest, expired, partial = "transit-20310107T110000Z.dump", "transit-20310106T110000Z.dump", "transit-20310108T110000Z.dump"
	for name, c := range map[string]struct {
		free, dumpExit, hashExit string
		newFiles                 int
		backedUp, noPair         bool
	}{
		"room for a dump":    {"5000000", "0", "0", 2, true, false},
		"no room for a dump": {"4999999", "0", "0", 0, false, false},
		"dump fails":         {"5000000", "1", "0", 0, false, false},
		"checksum fails":     {"5000000", "0", "1", 2, false, false},
		"no complete dump":   {"4999999", "0", "0", 0, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(path, body string, mode os.FileMode, age time.Duration) {
				t.Helper()
				p := filepath.Join(dir, path)
				if e := os.MkdirAll(filepath.Dir(p), 0o755); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(p, []byte(body), mode); e != nil {
					t.Fatal(e)
				}
				at := time.Now().Add(-age)
				if e := os.Chtimes(p, at, at); e != nil {
					t.Fatal(e)
				}
			}
			for _, f := range []string{"lib.sh", "backup.sh", "maintain.sh"} {
				b, e := os.ReadFile("../../ops/" + f)
				if e != nil {
					t.Fatal(e)
				}
				write("ops/"+f, string(b), 0o755, 0)
			}
			for _, tool := range []string{"docker", "df", "shasum"} {
				write("bin/"+tool, stub, 0o755, 0)
			}
			write(".deploy/current", "tag\n", 0o644, 0)
			day := 24 * time.Hour
			const orphan = "transit-20310109T110000Z.dump.sha256"
			write("backups/"+orphan, "x", 0o644, 9*day)
			write("backups/"+partial, "x", 0o644, 10*day)
			wantOld := []string{partial, orphan}
			if !c.noPair {
				for file, age := range map[string]time.Duration{expired: 30 * day, newest: 20 * day} {
					write("backups/"+file, "x", 0o644, age)
					write("backups/"+file+".sha256", "x", 0o644, age)
				}
				wantOld = []string{newest, newest + ".sha256"}
			}
			cmd := exec.Command(filepath.Join(dir, "ops/maintain.sh"))
			cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"), "LOG="+dir+"/log", "FREE_KB="+c.free, "DUMP_EXIT="+c.dumpExit, "HASH_EXIT="+c.hashExit)
			out, e := cmd.CombinedOutput()
			if (e == nil) != c.backedUp {
				t.Fatalf("%v\n%s", e, out)
			}
			if log, e := os.ReadFile(dir + "/log"); e != nil || strings.TrimSpace(string(log)) != "pruned" {
				t.Fatalf("prune did not run once: %q %v\n%s", log, e, out)
			}
			var old []string
			created, complete := 0, false
			files, e := os.ReadDir(dir + "/backups")
			if e != nil {
				t.Fatal(e)
			}
			for _, f := range files {
				if strings.HasPrefix(f.Name(), "transit-2031") {
					old = append(old, f.Name())
				} else {
					created++
					complete = complete || strings.HasSuffix(f.Name(), ".sha256")
				}
			}
			if !slices.Equal(old, wantOld) {
				t.Fatalf("kept %v, want %v", old, wantOld)
			}
			if created != c.newFiles || complete != c.backedUp {
				t.Fatalf("%d new files, want %d; checksum file %v, want %v", created, c.newFiles, complete, c.backedUp)
			}
		})
	}
}

func TestScheduleRefreshUsesLatestImport(t *testing.T) {
	const docker = `#!/bin/sh
case "$*" in
"compose version") ;;
*"psql "*"SELECT id FROM schedules ORDER BY imported_at DESC,id LIMIT 1") echo "$LATEST" ;;
*"api schedule /gtfs.zip") echo imported ;;
*) exit 1 ;;
esac
`
	dir := t.TempDir()
	for _, sub := range []string{"ops", ".deploy"} {
		if e := os.Mkdir(dir+"/"+sub, 0o755); e != nil {
			t.Fatal(e)
		}
	}
	for _, name := range []string{"lib.sh", "schedule.sh"} {
		src, e := filepath.Abs("../../ops/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.Symlink(src, dir+"/ops/"+name); e != nil {
			t.Fatal(e)
		}
	}
	for path, body := range map[string]string{"docker": docker, ".deploy/current": "tag", "download": "published", ".deploy/gtfs.zip": "published"} {
		if e := os.WriteFile(dir+"/"+path, []byte(body), 0o755); e != nil {
			t.Fatal(e)
		}
	}
	refresh := func(latest string) (string, error) {
		cmd := exec.Command(dir + "/ops/schedule.sh")
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "SCHEDULE_URL=file://"+dir+"/download", "LATEST="+latest)
		out, e := cmd.CombinedOutput()
		return string(out), e
	}
	for _, c := range []struct{ latest, want string }{
		{Hash([]byte("restored")), "imported\n"},
		{Hash([]byte("published")), ""},
		{"", "imported\n"},
	} {
		if out, e := refresh(c.latest); e != nil || out != c.want {
			t.Errorf("latest %q: got %q (%v), want %q", c.latest, out, e, c.want)
		}
	}
	if e := os.Mkdir(dir+"/.deploy/gtfs.new", 0o755); e != nil {
		t.Fatal(e)
	}
	_, _ = refresh("")
	if out, e := refresh(""); e != nil || out != "imported\n" {
		t.Errorf("second run after a leftover directory: got %q (%v)", out, e)
	}
}
