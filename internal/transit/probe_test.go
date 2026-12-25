package transit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeReportsEachFailure(t *testing.T) {
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, e := exec.LookPath(tool); e != nil {
			t.Skip(e)
		}
	}
	now := time.Now().Unix()
	feed := func(age int64) string { return fmt.Sprintf(`{"source_time":%d}`, now-age) }
	vehicles := func(age int64) string { return `{"status":` + feed(age) + `}` }
	maintenance := func(age int64, disk int, ends string) string {
		return fmt.Sprintf(`{"finished_at":%d,"disk_used_percent":%d,"schedule_ends":"%s"}`, now-age, disk, ends)
	}
	good := map[string]string{
		"/v1/vehicles":    vehicles(30),
		"/v1/feed-status": feed(30),
		"/v1/departures":  `{"departures":[]}`,
		"/v1/maintenance": maintenance(3600, 40, "2999-01-01"),
	}
	type pages map[string]string
	for name, c := range map[string]struct {
		broken pages
		want   []string
	}{
		"healthy":                  {nil, nil},
		"short gap at METRO":       {pages{"/v1/feed-status": feed(750), "/v1/vehicles": vehicles(750)}, nil},
		"database down":            {pages{"/v1/feed-status": "", "/v1/departures": ""}, []string{"/v1/feed-status does not answer", "/v1/departures does not answer"}},
		"ingestion stopped":        {pages{"/v1/feed-status": feed(1200)}, []string{"Predictions are 12"}},
		"vehicles stopped":         {pages{"/v1/vehicles": vehicles(1200)}, []string{"Vehicles are 12"}},
		"vehicles down":            {pages{"/v1/vehicles": ""}, []string{"/v1/vehicles does not answer"}},
		"outbound network down":    {pages{"/v1/feed-status": feed(1200), "/v1/vehicles": vehicles(1200)}, []string{"Predictions are 12", "Vehicles are 12"}},
		"nothing published yet":    {pages{"/v1/feed-status": `{"source_time":null}`}, []string{"/v1/feed-status does not answer"}},
		"another page answers":     {pages{"/v1/departures": "<html></html>", "/v1/maintenance": "<html></html>"}, []string{"/v1/departures does not answer", "/v1/maintenance does not answer"}},
		"maintenance failing":      {pages{"/v1/maintenance": maintenance(30*3600, 40, "2999-01-01")}, []string{"last finished 30 h ago"}},
		"no maintenance file":      {pages{"/v1/maintenance": ""}, []string{"/v1/maintenance does not answer"}},
		"disk filling":             {pages{"/v1/maintenance": maintenance(3600, 85, "2999-01-01")}, []string{"85% full"}},
		"no schedule covers today": {pages{"/v1/maintenance": maintenance(3600, 40, "2026-12-16")}, []string{"No imported METRO schedule"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, ok := c.broken[r.URL.Path]
				if !ok {
					b = good[r.URL.Path]
				}
				if b == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				fmt.Fprint(w, b)
			}))
			defer ts.Close()
			cmd := exec.Command("bash", "../../ops/probe.sh", ts.URL)
			cmd.Env = append(os.Environ(), "RETRY_DELAY=0")
			b, e := cmd.Output()
			out := string(b)
			if (e == nil) != (len(c.want) == 0) || strings.Count(out, "\n") != len(c.want) {
				t.Fatalf("got %q (%v), want %q", out, e, c.want)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("got %q, want %q", out, w)
				}
			}
		})
	}
}

func TestReportKeepsOneIssuePerOutage(t *testing.T) {
	const gh = `#!/bin/sh
case "$1 $2" in
"issue list") printf '%s' "$OPEN" ;;
"issue view") printf '%s\n' "$LAST" ;;
*) printf '%s|' "$@" >> "$LOG"; echo >> "$LOG" ;;
esac
`
	const disk, down = "- The disk is 81% full.", "- /v1/feed-status does not answer."
	const label = "label|create|outage|--force|\n"
	for name, c := range map[string]struct{ problems, open, last, want string }{
		"healthy":                   {"", "", "", ""},
		"recovered":                 {"", "7", down, "issue|close|7|--comment|All checks pass again.|\n"},
		"new outage":                {down, "", "", label + "issue|create|--title|Transit service check is failing|--label|outage|--assignee|owner|--body|" + down + "|\n"},
		"same problem, new number":  {disk, "7", "- The disk is 80% full.", ""},
		"second problem while open": {disk + "\n" + down, "7", disk, "issue|comment|7|--body|" + disk + "\n" + down + "|\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script, e := os.ReadFile("../../ops/report.sh")
			if e != nil {
				t.Fatal(e)
			}
			for path, body := range map[string]string{
				"ops/report.sh": string(script),
				"ops/probe.sh":  "#!/bin/sh\n[ -z \"$PROBLEMS\" ] || { echo \"$PROBLEMS\"; exit 1; }\n",
				"bin/gh":        gh,
			} {
				p := filepath.Join(dir, path)
				if e = os.MkdirAll(filepath.Dir(p), 0o755); e == nil {
					e = os.WriteFile(p, []byte(body), 0o755)
				}
				if e != nil {
					t.Fatal(e)
				}
			}
			cmd := exec.Command(dir+"/ops/report.sh", "http://unused")
			cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"), "GITHUB_REPOSITORY_OWNER=owner", "LOG="+dir+"/log", "PROBLEMS="+c.problems, "OPEN="+c.open, "LAST="+c.last)
			if out, e := cmd.CombinedOutput(); e != nil {
				t.Fatalf("%v\n%s", e, out)
			}
			log, _ := os.ReadFile(dir + "/log")
			if string(log) != c.want {
				t.Fatalf("got %q\nwant %q", log, c.want)
			}
		})
	}
}

func TestUptimeReminderOncePerCommit(t *testing.T) {
	const gh = `#!/bin/sh
case "$*" in
"issue list --label uptime-reminder --state all --limit 1 "*) echo "$ISSUES" ;;
*) printf '%s|' "$@"; echo ;;
esac
`
	const open = `[{"number":8,"state":"OPEN","body":"Last commit: abc"}]`
	const create = "label|create|uptime-reminder|--force|\n" +
		"issue|create|--title|Transit uptime check stops on 2024-03-01 UTC|--label|uptime-reminder|--assignee|owner|--body|GitHub stops this check on 2024-03-01 UTC, 60 days after the last commit. Any commit to main before then prevents this. Last commit: abc|\n"
	dir := t.TempDir()
	for name, body := range map[string]string{
		"gh":   gh,
		"git":  "#!/bin/sh\necho \"$COMMIT 1704067200\"\n",
		"date": "#!/bin/sh\necho \"$NOW\"\n",
	} {
		if e := os.WriteFile(dir+"/"+name, []byte(body), 0o755); e != nil {
			t.Fatal(e)
		}
	}
	for name, c := range map[string]struct {
		age                  int
		commit, issues, want string
	}{
		"too early":       {50*86400 - 1, "abc", "[]", ""},
		"day 50":          {50 * 86400, "abc", "[]", create},
		"already open":    {51 * 86400, "abc", open, ""},
		"manually closed": {52 * 86400, "abc", strings.Replace(open, "OPEN", "CLOSED", 1), ""},
		"new commit":      {0, "def", open, "issue|close|8|\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("../../ops/remind.sh")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_REPOSITORY_OWNER=owner",
				fmt.Sprintf("NOW=%d", 1704067200+c.age), "COMMIT="+c.commit, "ISSUES="+c.issues)
			if out, e := cmd.CombinedOutput(); e != nil || string(out) != c.want {
				t.Fatalf("got %q (%v), want %q", out, e, c.want)
			}
		})
	}
}
