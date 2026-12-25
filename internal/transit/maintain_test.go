package transit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestScheduleEndsAtTheFirstGap(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	query, e := os.ReadFile("../../ops/schedule-ends.sql")
	if e != nil {
		t.Fatal(e)
	}
	type span struct{ from, to int }
	for name, c := range map[string]struct {
		calendars []span
		added     []int
		want      int
	}{
		"one schedule":             {[]span{{-90, 20}}, nil, 20},
		"next one follows":         {[]span{{-90, 2}, {3, 60}}, nil, 60},
		"gap before the next one":  {[]span{{-90, 2}, {4, 60}}, nil, 2},
		"gap filled by added date": {[]span{{-90, 2}, {4, 60}}, []int{3}, 60},
		"today in the gap":         {[]span{{-90, -5}, {4, 60}}, nil, -1},
		"nothing imported":         {nil, nil, -1},
		"no gap within 400 days":   {[]span{{-90, 500}}, nil, 400},
	} {
		t.Run(name, func(t *testing.T) {
			tx, e := s.DB.Begin(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer tx.Rollback(ctx)
			// Temporary tables hide the real ones for this transaction.
			if _, e = tx.Exec(ctx, "CREATE TEMP TABLE calendars(start_date date, end_date date) ON COMMIT DROP; CREATE TEMP TABLE calendar_dates(date date, added boolean) ON COMMIT DROP"); e != nil {
				t.Fatal(e)
			}
			const today = "(now() AT TIME ZONE 'America/Los_Angeles')::date"
			for _, v := range c.calendars {
				if _, e = tx.Exec(ctx, "INSERT INTO calendars VALUES("+today+"+$1::int,"+today+"+$2::int)", v.from, v.to); e != nil {
					t.Fatal(e)
				}
			}
			for _, d := range c.added {
				if _, e = tx.Exec(ctx, "INSERT INTO calendar_dates VALUES("+today+"+$1::int,true)", d); e != nil {
					t.Fatal(e)
				}
			}
			var got int
			if e = tx.QueryRow(ctx, "SELECT ("+strings.TrimRight(strings.TrimSpace(string(query)), ";")+"\n) - "+today).Scan(&got); e != nil || got != c.want {
				t.Errorf("day %d (%v), want %d", got, e, c.want)
			}
		})
	}
}

func TestFeedDaysKeepFinishedDays(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	record, e := os.ReadFile("../../ops/feed-days.sql")
	if e != nil {
		t.Fatal(e)
	}
	tx, e := s.DB.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	run := func(sql string, args ...any) {
		t.Helper()
		if _, e := tx.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	// This schema hides the real tables, the clock and the creation time of the database.
	run(`CREATE SCHEMA mock; SET LOCAL search_path = mock, pg_catalog;
		CREATE TABLE captures(id bigint, ns text, feed text, source_time bigint);
		CREATE TABLE outcomes(capture bigint, outcome text, processed_at timestamptz);
		CREATE FUNCTION now() RETURNS timestamptz LANGUAGE sql STABLE AS $$SELECT current_setting('mock.now')::timestamptz$$;
		CREATE FUNCTION pg_stat_file(text) RETURNS TABLE(modification timestamptz) LANGUAGE sql STABLE AS $$SELECT current_setting('mock.created')::timestamptz$$`)
	const noon = 12 * 3600
	for id, c := range []struct {
		at, source  int // seconds after 2031-03-07 began
		ns, outcome string
	}{
		{-30, -40, "live", "published"},
		{noon, noon - 10, "live", "published"},
		{noon + 60, noon + 55, "live", "published"},
		{noon + 120, noon + 115, "live", "late"},
		{noon + 120, noon + 115, "replay-x", "published"},
		{86370, 86365, "live", "published"},
		{86430, 86425, "live", "published"},
	} {
		run("INSERT INTO captures VALUES($1,$2,'trips',extract(epoch FROM '2031-03-07Z'::timestamptz)::bigint+$3)", id, c.ns, c.source)
		run("INSERT INTO outcomes VALUES($1,$2,'2031-03-07Z'::timestamptz+make_interval(secs => $3::int))", id, c.outcome, c.at)
	}
	// New predictions, seconds with the newest at most 90 s old, seconds at most 15 minutes old.
	restored := []string{"2031-03-04 0 0 0", "2031-03-05 0 0 0", "2031-03-06 1 30 30"}
	all := append([]string{"2031-03-02 0 0 0", "2031-03-03 0 0 0"}, append(restored, fmt.Sprintf("2031-03-07 3 %d %d", 50+60+85+30, 860+60+895+30))...)
	for _, step := range []struct {
		now, created string
		want         []string
	}{
		{"2031-03-08 00:59Z", "2031-03-03 12:00Z", restored},
		{"2031-03-08 01:00Z", "2031-01-01 12:00Z", all},
		{"2031-03-08 23:00Z", "2031-01-01 12:00Z", all},
	} {
		run("SELECT set_config('mock.now',$1,true),set_config('mock.created',$2,true)", step.now, step.created)
		run(string(record))
		rows, e := tx.Query(ctx, "SELECT concat_ws(' ',day,published,fresh_seconds,within_15_min_seconds) FROM feed_days ORDER BY day")
		if e != nil {
			t.Fatal(e)
		}
		got, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil || !slices.Equal(got, step.want) {
			t.Fatalf("at %s: %q %v, want %q", step.now, got, e, step.want)
		}
		if step.now == "2031-03-08 01:00Z" {
			run("DELETE FROM outcomes; DELETE FROM captures")
		}
	}
}

func TestFeedDaysGiveUpOnALock(t *testing.T) {
	s, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	record, e := os.ReadFile("../../ops/feed-days.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.DB.Exec(ctx, "CREATE TABLE feed_days(LIKE captures)"); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _, _ = s.DB.Exec(context.Background(), "DROP TABLE feed_days") })
	holder, e := s.DB.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer holder.Rollback(ctx)
	if _, e = holder.Exec(ctx, "LOCK feed_days IN SHARE MODE"); e != nil {
		t.Fatal(e)
	}
	tx, e := s.DB.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	var pg *pgconn.PgError
	if _, e = tx.Exec(ctx, strings.Replace(string(record), "'5s'", "'50ms'", 1)); !errors.As(e, &pg) || pg.Code != "55P03" {
		t.Fatalf("got %v, want a lock timeout", e)
	}
}

func TestMaintainOnANearlyFullDisk(t *testing.T) {
	const stub = `#!/bin/sh
case "$0 $*" in
*/df*) printf 'Filesystem 1024-blocks Used Available Capacity Mounted\n/dev/x 20000000 1 %s 50%% /\n' "$FREE_KB" ;;
*pg_database_size*) echo 5000000 ;;
*ON_ERROR_STOP*) exit "$RECORD_EXIT" ;;
*psql*) echo 2031-02-01 ;;
*pg_dump*" --lock-wait-timeout=1min "*) echo dump; exit "$DUMP_EXIT" ;;
*pg_dump*) echo "missing one-minute lock timeout" >&2; exit 1 ;;
*/shasum*) echo hash; exit "$HASH_EXIT" ;;
*prune) echo pruned >> "$LOG" ;;
esac
`
	const newest, expired, partial = "transit-20310107T110000Z.dump", "transit-20310106T110000Z.dump", "transit-20310108T110000Z.dump"
	for name, c := range map[string]struct {
		free, dumpExit, hashExit, refreshExit string
		newFiles                              int
		backedUp, noPair, noRecord            bool
	}{
		"room for a dump":    {"5000000", "0", "0", "0", 2, true, false, false},
		"no room for a dump": {"4999999", "0", "0", "0", 0, false, false, false},
		"dump fails":         {"5000000", "1", "0", "0", 0, false, false, false},
		"checksum fails":     {"5000000", "0", "1", "0", 2, false, false, false},
		"no complete dump":   {"4999999", "0", "0", "0", 0, false, true, false},
		"refresh fails":      {"5000000", "0", "0", "1", 2, true, false, false},
		"daily record fails": {"5000000", "0", "0", "0", 2, true, false, true},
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
			for _, f := range []string{"lib.sh", "backup.sh", "maintain.sh", "schedule-ends.sql", "feed-days.sql"} {
				b, e := os.ReadFile("../../ops/" + f)
				if e != nil {
					t.Fatal(e)
				}
				write("ops/"+f, string(b), 0o755, 0)
			}
			for _, tool := range []string{"docker", "df", "shasum"} {
				write("bin/"+tool, stub, 0o755, 0)
			}
			write("ops/schedule.sh", "#!/bin/sh\nexit "+c.refreshExit+"\n", 0o755, 0)
			write(".deploy/current", "tag\n", 0o644, 0)
			write(".deploy/schedule-checked", "1111\n", 0o644, 0)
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
			finishes, recordExit := c.backedUp && !c.noRecord, "0"
			if c.noRecord {
				recordExit = "1"
			}
			started := time.Now().Unix()
			cmd := exec.Command(filepath.Join(dir, "ops/maintain.sh"))
			cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"), "LOG="+dir+"/log", "FREE_KB="+c.free, "DUMP_EXIT="+c.dumpExit, "HASH_EXIT="+c.hashExit, "RECORD_EXIT="+recordExit)
			out, e := cmd.CombinedOutput()
			if (e == nil) != finishes {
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
			b, e := os.ReadFile(dir + "/status/maintenance.json")
			if (e == nil) != finishes {
				t.Fatalf("status %q %v", b, e)
			}
			if e != nil {
				return
			}
			var status struct {
				Finished int64  `json:"finished_at"`
				Disk     int    `json:"disk_used_percent"`
				Checked  int64  `json:"schedule_checked_at"`
				Ends     string `json:"schedule_ends"`
			}
			if e = json.Unmarshal(b, &status); e != nil || status.Finished < started || status.Disk != 50 || status.Ends != "2031-02-01" ||
				(c.refreshExit == "0" && status.Checked < started) || (c.refreshExit != "0" && status.Checked != 1111) {
				t.Fatalf("status %q %v", b, e)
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
