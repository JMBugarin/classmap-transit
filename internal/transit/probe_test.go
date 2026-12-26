package transit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	trips := func(file, trip int64) string {
		return fmt.Sprintf(`{"source_time":%d,"newest_event_time":%d}`, now-file, now-trip)
	}
	feed := func(age int64) string { return trips(age, age) }
	empty := fmt.Sprintf(`{"source_time":%d,"newest_event_time":null}`, now-30)
	vehicles := func(age int64) string { return `{"status":` + feed(age) + `}` }
	maintenance := func(age int64, disk int, checked int64, ends string) string {
		return fmt.Sprintf(`{"finished_at":%d,"disk_used_percent":%d,"schedule_checked_at":%d,"schedule_ends":"%s"}`, now-age, disk, now-checked, ends)
	}
	const hour, day = 3600, 86400
	good := map[string]string{
		"/v1/vehicles":    vehicles(30),
		"/v1/feed-status": feed(30),
		"/v1/departures":  `{"departures":[]}`,
		"/v1/maintenance": maintenance(hour, 40, hour, "2999-01-01"),
	}
	type pages map[string]string
	marker := filepath.Join(t.TempDir(), "ran")
	invalidFeed := []string{"/v1/feed-status does not answer"}
	invalidMaintenance := []string{"/v1/maintenance does not answer"}
	silent := []string{"no trip in it was updated"}
	for name, c := range map[string]struct {
		broken pages
		want   []string
	}{
		"healthy":                  {nil, nil},
		"trip time as string":      {pages{"/v1/feed-status": fmt.Sprintf(`{"source_time":%d,"newest_event_time":"%d"}`, now, now)}, invalidFeed},
		"command in trip time":     {pages{"/v1/feed-status": fmt.Sprintf(`{"source_time":%d,"newest_event_time":"BASH_VERSINFO[$(touch${IFS}$MARKER)0]"}`, now)}, invalidFeed},
		"fractional file time":     {pages{"/v1/feed-status": fmt.Sprintf(`{"source_time":%d.5,"newest_event_time":%d}`, now, now)}, invalidFeed},
		"huge vehicle time":        {pages{"/v1/vehicles": `{"status":{"source_time":18446744073709551615}}`}, []string{"/v1/vehicles does not answer"}},
		"negative disk use":        {pages{"/v1/maintenance": maintenance(hour, -1, hour, "2999-01-01")}, invalidMaintenance},
		"negative finish time":     {pages{"/v1/maintenance": maintenance(now+1, 40, hour, "2999-01-01")}, invalidMaintenance},
		"negative check time":      {pages{"/v1/maintenance": maintenance(hour, 40, now+1, "2999-01-01")}, invalidMaintenance},
		"short gap at METRO":       {pages{"/v1/feed-status": feed(750), "/v1/vehicles": vehicles(750)}, nil},
		"database down":            {pages{"/v1/feed-status": "", "/v1/departures": ""}, []string{"/v1/feed-status does not answer", "/v1/departures does not answer"}},
		"ingestion stopped":        {pages{"/v1/feed-status": feed(1200)}, []string{"Predictions are 12"}},
		"vehicles stopped":         {pages{"/v1/vehicles": vehicles(1200)}, []string{"Vehicles are 12"}},
		"vehicles down":            {pages{"/v1/vehicles": ""}, []string{"/v1/vehicles does not answer"}},
		"outbound network down":    {pages{"/v1/feed-status": feed(1200), "/v1/vehicles": vehicles(1200)}, []string{"Predictions are 12", "Vehicles are 12"}},
		"API just restarted":       {pages{"/v1/vehicles": `once:{"status":{"source_time":null}}`}, nil},
		"nothing published yet":    {pages{"/v1/feed-status": `{"source_time":null}`}, []string{"/v1/feed-status does not answer"}},
		"another page answers":     {pages{"/v1/departures": "<html></html>", "/v1/maintenance": "<html></html>"}, []string{"/v1/departures does not answer", "/v1/maintenance does not answer"}},
		"maintenance failing":      {pages{"/v1/maintenance": maintenance(30*hour, 40, 30*hour, "2999-01-01")}, []string{"last finished 30 h ago"}},
		"no maintenance file":      {pages{"/v1/maintenance": ""}, []string{"/v1/maintenance does not answer"}},
		"disk filling":             {pages{"/v1/maintenance": maintenance(hour, 85, hour, "2999-01-01")}, []string{"85% full"}},
		"two refreshes failed":     {pages{"/v1/maintenance": maintenance(hour, 40, 2*day+hour, "2999-01-01")}, nil},
		"every refresh fails":      {pages{"/v1/maintenance": maintenance(hour, 40, 3*day+hour, "2999-01-01")}, []string{"schedule file was last checked 3 days ago"}},
		"no schedule covers today": {pages{"/v1/maintenance": maintenance(hour, 40, hour, "2026-12-16")}, []string{"No imported METRO schedule"}},
		"old trips, morning":       {pages{"/v1/feed-status": trips(30, 1200), "hour": "15"}, silent},
		"old trips, evening":       {pages{"/v1/feed-status": trips(30, 1200), "hour": "04"}, silent},
		"file without trips":       {pages{"/v1/feed-status": empty}, silent},
		"silent last bus":          {pages{"/v1/feed-status": trips(30, 1200), "hour": "05"}, nil},
		"silent first bus":         {pages{"/v1/feed-status": trips(30, 1200), "hour": "14"}, nil},
		"no trips at night":        {pages{"/v1/feed-status": empty, "hour": "08"}, nil},
		"stopped at night":         {pages{"/v1/feed-status": feed(1200), "hour": "08"}, []string{"Predictions are 12"}},
	} {
		hour := c.broken["hour"]
		if hour == "" {
			hour = "20"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var tries atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, ok := c.broken[r.URL.Path]
				if !ok {
					b = good[r.URL.Path]
				}
				if first, once := strings.CutPrefix(b, "once:"); once {
					if b = first; tries.Add(1) > 1 {
						b = good[r.URL.Path]
					}
				}
				if b == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				fmt.Fprint(w, b)
			}))
			defer ts.Close()
			cmd := exec.Command("bash", "../../ops/probe.sh", ts.URL)
			cmd.Env = append(os.Environ(), "RETRY_DELAY=0", "HOUR="+hour, "MARKER="+marker)
			b, e := cmd.Output()
			if name == "command in trip time" {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("probe ran a command or marker check failed: %v", err)
				}
			}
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

func TestAlarmCheckNeedsFreshPredictions(t *testing.T) {
	if _, e := exec.LookPath("python3"); e != nil {
		t.Skip(e)
	}
	template, e := os.ReadFile("../../ops/aws.yaml")
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"Handler: index.handler\n", `{URL: "https://32-188-109-110.sslip.io/v1/feed-status"}`} {
		if !strings.Contains(string(template), want) {
			t.Errorf("ops/aws.yaml has no %q", want)
		}
	}
	_, code, _ := strings.Cut(string(template), "ZipFile: |")
	code, _, _ = strings.Cut(code, "\n  CheckRole:")
	code = strings.ReplaceAll(code, "\n          ", "\n") + "\nhandler(None, None)\n"
	feed := func(file, trip int64) string {
		return fmt.Sprintf(`{"source_time":%d,"newest_event_time":%d}`, time.Now().Unix()-file, time.Now().Unix()-trip)
	}
	empty := fmt.Sprintf(`{"source_time":%d,"newest_event_time":null}`, time.Now().Unix()-30)
	const old, none = "The predictions are too old.", "There are no predictions."
	for name, c := range map[string]struct {
		body, want string
		hour       int
	}{
		"fresh":                       {feed(30, 30), "", 20},
		"short gap at METRO":          {feed(750, 750), "", 20},
		"ingestion stopped":           {feed(1200, 1200), old, 20},
		"ingestion stopped, at night": {feed(1200, 1200), old, 8},
		"every trip is old":           {feed(30, 1200), old, 15},
		"every trip is old, evening":  {feed(30, 1200), old, 4},
		"silent last bus":             {feed(30, 1200), "", 5},
		"silent first bus":            {feed(30, 1200), "", 14},
		"file without trips":          {empty, none, 20},
		"no trips at night":           {empty, "", 8},
		"nothing published yet":       {`{"source_time":null,"newest_event_time":null}`, none, 8},
		"another page answers":        {"<html></html>", "JSONDecodeError", 20},
		"database down":               {"", "HTTP Error 503", 20},
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if c.body == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				fmt.Fprint(w, c.body)
			}))
			defer ts.Close()
			cmd := exec.Command("python3", "-c", fmt.Sprintf("import time\ntime.gmtime = lambda: time.struct_time((2026, 1, 1, %d, 0, 0, 3, 1, 0))\n", c.hour)+code)
			cmd.Env = append(os.Environ(), "URL="+ts.URL)
			if out, e := cmd.CombinedOutput(); (e == nil) != (c.want == "") || !strings.Contains(string(out), c.want) {
				t.Fatalf("got %s(%v), want %q", out, e, c.want)
			}
		})
	}
}

func TestReportKeepsOneIssuePerOutage(t *testing.T) {
	const gh = `#!/bin/sh
case "$1 $2" in
"api repos/{owner}/{repo}/issues?labels=outage&state=open&per_page=1") printf '%s' "$OPEN" | jq -r "$4" ;;
"issue view") printf '%s' "$VIEW" | jq -r "$7" ;;
*) printf '%s|' "$@" >> "$LOG"; echo >> "$LOG" ;;
esac
`
	const disk, down = "- The disk is 81% full.", "- /v1/feed-status does not answer."
	const label = "label|create|outage|--force|\n"
	const none, open = `[]`, `[{"number":7}]`
	const bot, person = "github-actions", "someone"
	// view is the issue as GitHub returns it: its body, then author and text of each comment.
	view := func(body string, comments ...string) string {
		type comment struct {
			Author map[string]string `json:"author"`
			Body   string            `json:"body"`
		}
		list := []comment{}
		for i := 0; i < len(comments); i += 2 {
			list = append(list, comment{map[string]string{"login": comments[i]}, comments[i+1]})
		}
		b, _ := json.Marshal(map[string]any{"body": body, "comments": list})
		return string(b)
	}
	for name, c := range map[string]struct{ problems, open, view, want string }{
		"healthy":                   {"", none, "", ""},
		"recovered":                 {"", open, view(down), "issue|close|7|--comment|All checks pass again.|\n"},
		"new outage":                {down, none, "", label + "issue|create|--title|Transit service check is failing|--label|outage|--assignee|owner|--body|" + down + "|\n"},
		"same problem, new number":  {disk, open, view("- The disk is 80% full."), ""},
		"same after a note":         {disk, open, view(disk, person, "Looking at it."), ""},
		"same as the last report":   {down, open, view(disk, bot, down, person, "Restarting it."), ""},
		"second problem while open": {disk + "\n" + down, open, view(disk), "issue|comment|7|--body|" + disk + "\n" + down + "|\n"},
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
			cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"), "GITHUB_REPOSITORY_OWNER=owner", "LOG="+dir+"/log", "PROBLEMS="+c.problems, "OPEN="+c.open, "VIEW="+c.view)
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
"api repos/{owner}/{repo}/issues?labels=uptime-reminder&state=all&per_page=1") printf '%s' "$ISSUES" ;;
*) printf '%s|' "$@"; echo ;;
esac
`
	const open = `[{"number":8,"state":"open","body":"Last commit: abc"}]`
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
		"manually closed": {52 * 86400, "abc", strings.Replace(open, "open", "closed", 1), ""},
		"edited":          {52 * 86400, "abc", strings.Replace(open, "abc", `abc\r\nOn holiday until May.`, 1), ""},
		"emptied":         {51 * 86400, "abc", `[{"number":8,"state":"closed","body":null}]`, create},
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
