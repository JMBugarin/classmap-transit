package transit

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	gtfs "github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"google.golang.org/protobuf/proto"
)

func TestOpenAPIMatchesRoutes(t *testing.T) {
	f, e := os.Open("../../api/openapi.yaml")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	spec := []string{}
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "paths:" {
			in = true
			continue
		}
		if in && line != "" && !strings.HasPrefix(line, " ") {
			break
		}
		if in && strings.HasPrefix(line, "  /") {
			spec = append(spec, strings.TrimSuffix(strings.TrimSpace(line), ":"))
		}
	}
	got := slices.Clone(Routes)
	slices.Sort(got)
	slices.Sort(spec)
	if !slices.Equal(got, spec) {
		t.Fatalf("spec %v routes %v", spec, got)
	}
}

func TestFetchBounds(t *testing.T) {
	big := strings.Repeat("x", maxFeedBytes+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(503)
		case "/big":
			_, _ = w.Write([]byte(big))
		default:
			if !strings.Contains(r.Header.Get("Accept"), "protobuf") {
				w.WriteHeader(406)
				return
			}
			_, _ = w.Write(capture(1000, "a"))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	if _, e := Fetch(ctx, srv.Client(), srv.URL+"/fail"); e == nil || !strings.Contains(e.Error(), "503") {
		t.Fatal(e)
	}
	if _, e := Fetch(ctx, srv.Client(), srv.URL+"/big"); e == nil {
		t.Fatal("accepted oversize feed")
	}
	b, e := Fetch(ctx, srv.Client(), srv.URL+"/ok")
	if e != nil || len(b) == 0 {
		t.Fatal(e)
	}
}

func TestPollAcceptsCapture(t *testing.T) {
	s, _ := setup(t)
	now := time.Now()
	raw := capture(uint64(now.UnixNano()), "poll-stop")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(raw) }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Poll(ctx, s, srv.Client(), srv.URL, "", time.Hour, t.Logf)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if e := s.DB.QueryRow(context.Background(), "SELECT count(*) FROM captures WHERE ns='live' AND hash=$1", Hash(raw)).Scan(&n); e != nil {
			t.Fatal(e)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("poll did not accept")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestPredictionFreshnessUsesFeedTimeWithoutEventTime(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	now := time.Now()
	s.Now = func() time.Time { return now }
	m := &gtfs.FeedMessage{Header: &gtfs.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(now.Unix()))}, Entity: []*gtfs.FeedEntity{{Id: proto.String("e"), TripUpdate: &gtfs.TripUpdate{Trip: &gtfs.TripDescriptor{TripId: proto.String("t")}, StopTimeUpdate: []*gtfs.TripUpdate_StopTimeUpdate{{StopId: proto.String("no-event-stop"), Departure: &gtfs.TripUpdate_StopTimeEvent{Time: proto.Int64(now.Unix() + 120)}}}}}}}
	b, _ := proto.Marshal(m)
	id := process(t, s, ns, b)
	if _, e := s.DB.Exec(ctx, "INSERT INTO feed_state(ns,feed,generation,source_time,hash) VALUES('live','trips',$1,$2,'test') ON CONFLICT(ns,feed) DO UPDATE SET generation=$1,source_time=$2", id, now.Unix()); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	(&API{Store: s}).ServeHTTP(w, httptest.NewRequest("GET", "/v1/departures?stop=no-event-stop", nil))
	var x Departures
	if e := json.Unmarshal(w.Body.Bytes(), &x); e != nil || len(x.Departures) != 1 || x.Departures[0].Kind != "fresh" {
		t.Fatal(w.Body.String())
	}
	w = httptest.NewRecorder()
	(&API{Store: s}).ServeHTTP(w, httptest.NewRequest("GET", "/v1/ops", nil))
	var o Ops
	if e := json.Unmarshal(w.Body.Bytes(), &o); e != nil || o.Status.Freshness != "fresh" || o.Jobs == nil {
		t.Fatal(w.Body.String())
	}
}

type Departures struct {
	Status     Status      `json:"status"`
	Departures []Departure `json:"departures"`
}

func TestImportRealMetroSchedule(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	raw, e := os.ReadFile("../../fixtures/metro-static.zip")
	if e != nil {
		t.Fatal(e)
	}
	started := time.Now()
	id, e := s.ImportSchedule(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("import %s in %s", id[:12], time.Since(started))
	if again, e := s.ImportSchedule(ctx, raw); e != nil || again != id {
		t.Fatal("re-import not idempotent", e)
	}
	var stopTimes, trips int
	if e = s.DB.QueryRow(ctx, "SELECT (SELECT count(*) FROM stop_times WHERE version=$1),(SELECT count(*) FROM trips WHERE version=$1)", id).Scan(&stopTimes, &trips); e != nil {
		t.Fatal(e)
	}
	if stopTimes != 235038 || trips != 6362 {
		t.Fatal(stopTimes, trips)
	}
	var stop string
	if e = s.DB.QueryRow(ctx, "SELECT stop FROM stop_times WHERE version=$1 GROUP BY stop ORDER BY count(*) DESC, stop LIMIT 1", id).Scan(&stop); e != nil {
		t.Fatal(e)
	}
	loc, _ := time.LoadLocation("America/Los_Angeles")
	at := time.Date(2026, 11, 16, 8, 0, 0, 0, loc)
	got, e := s.Scheduled(ctx, stop, 5, at)
	if e != nil || len(got) == 0 {
		t.Fatal("no scheduled departures", e)
	}
	for i, d := range got {
		if d.Kind != "scheduled" || d.Time < at.Unix() || (i > 0 && d.Time < got[i-1].Time) {
			t.Fatal(got)
		}
		if d.Route == nil || d.Headsign == nil || *d.Headsign == "" || strings.HasPrefix(*d.Headsign, *d.Route+" - ") {
			t.Fatalf("route and sign of %+v", d)
		}
	}
}

func gtfsZip(t *testing.T, from, to, departure string, added ...string) []byte {
	t.Helper()
	exceptions := "service_id,date,exception_type\n"
	for _, d := range added {
		exceptions += "d," + d + ",1\n"
	}
	return zipOf(t, map[string]string{
		"agency.txt":         "agency_id,agency_timezone\n1,America/Los_Angeles\n",
		"calendar_dates.txt": exceptions,
		"routes.txt":         "route_id,route_short_name,route_long_name\nr,1,One\n",
		"stops.txt":          "stop_id,stop_name\nchangeover,Changeover\n",
		"calendar.txt":       "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nd,1,1,1,1,1,1,1," + from + "," + to + "\n",
		"trips.txt":          "route_id,service_id,trip_id\nr,d,day-" + from + "\nr,d,late-" + from + "\n",
		"stop_times.txt":     "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nday-" + from + "," + departure + "," + departure + ",changeover,1\nlate-" + from + ",25:30:00,25:30:00,changeover,1\n",
	})
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, body := range files {
		w, e := z.Create(name)
		if e == nil {
			_, e = io.WriteString(w, body)
		}
		if e != nil {
			t.Fatal(e)
		}
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

func TestScheduledUsesScheduleInEffect(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	for _, raw := range [][]byte{gtfsZip(t, "20310910", "20311216", "08:00:00"), gtfsZip(t, "20311217", "20320224", "09:00:00", "20320301")} {
		if _, e := s.ImportSchedule(ctx, raw); e != nil {
			t.Fatal(e)
		}
	}
	loc, _ := time.LoadLocation("America/Los_Angeles")
	for name, c := range map[string]struct {
		at   time.Time
		want []string
	}{
		"next schedule imported early": {time.Date(2031, 12, 10, 7, 0, 0, 0, loc), []string{"day-20310910", "late-20310910"}},
		"changeover night":             {time.Date(2031, 12, 17, 0, 30, 0, 0, loc), []string{"late-20310910", "day-20311217", "late-20311217"}},
		"next schedule in effect":      {time.Date(2031, 12, 18, 7, 0, 0, 0, loc), []string{"day-20311217", "late-20311217"}},
		"added date after the end":     {time.Date(2032, 3, 1, 7, 0, 0, 0, loc), []string{"day-20311217", "late-20311217"}},
		"nothing in effect":            {time.Date(2032, 3, 10, 7, 0, 0, 0, loc), nil},
	} {
		got, e := s.Scheduled(ctx, "changeover", 10, c.at)
		if e != nil {
			t.Fatal(name, e)
		}
		var trips []string
		for _, d := range got {
			trips = append(trips, d.Trip)
		}
		if !slices.Equal(trips, c.want) {
			t.Errorf("%s: got %v want %v", name, trips, c.want)
		}
	}
}

func TestDeparturesNameTheRouteAndSign(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	loc, _ := time.LoadLocation("America/Los_Angeles")
	for _, c := range [][3]string{{"18", "20350910", "20351216"}, {"19", "20351217", "20360224"}} {
		raw := zipOf(t, map[string]string{
			"agency.txt":   "agency_id,agency_timezone\n1,America/Los_Angeles\n",
			"routes.txt":   "route_id,route_short_name,route_long_name\n" + c[0] + "," + c[0] + ",Loop\n",
			"stops.txt":    "stop_id,stop_name\nsigns,Signs\nother,Other\n",
			"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nd,1,1,1,1,1,1,1," + c[1] + "," + c[2] + "\n",
			"trips.txt":    "route_id,service_id,trip_id,trip_headsign\n" + c[0] + ",d,loop,Campus\n" + c[0] + ",d,late,Campus\n" + c[0] + ",d,bare,\n" + c[0] + ",d,elsewhere,Campus\n",
			"stop_times.txt": "trip_id,departure_time,stop_id,stop_sequence,stop_headsign\n" +
				"loop,10:00:00,signs,1,\n" +
				"loop,10:40:00,signs,9," + c[0] + " - Downtown\n" +
				"late,24:30:00,signs,1," + c[0] + " - Last bus\n" +
				"bare,11:00:00,signs,1,\n" +
				"elsewhere,10:00:00,other,1,\n",
		})
		id, e := s.ImportSchedule(ctx, raw)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.DB.Exec(ctx, "UPDATE stop_times SET headsign=NULL WHERE version=$1", id); e != nil {
			t.Fatal(e)
		}
		if again, e := s.ImportSchedule(ctx, raw); e != nil || again != id {
			t.Fatal("signs not added to an earlier import", e)
		}
	}
	type visit struct{ minutes, sequence int }
	morning := time.Date(2035, 12, 16, 9, 50, 0, 0, loc)
	for name, c := range map[string]struct {
		now       time.Time
		predicted map[string][]visit
		want      []string
	}{
		"25 minutes late":      {morning, map[string][]visit{"loop": {{35, 1}, {75, 9}}}, []string{"loop 18 Campus fresh", "loop 18 Downtown fresh"}},
		"no stop sequence":     {morning, map[string][]visit{"loop": {{12, 0}, {53, 0}}}, []string{"loop 18 Campus fresh", "loop 18 Downtown fresh"}},
		"repeated sequence":    {morning, map[string][]visit{"loop": {{12, 9}, {53, 9}}}, []string{"loop 18 Downtown fresh", "loop 18 Downtown fresh"}},
		"not in the schedule":  {morning, map[string][]visit{"extra": {{60, 1}}, "elsewhere": {{61, 1}}, "bare": {{70, 1}}}, []string{"extra ? ? fresh", "elsewhere ? ? fresh", "bare 18 ? fresh"}},
		"after midnight":       {time.Date(2035, 12, 17, 0, 20, 0, 0, loc), map[string][]visit{"late": {{15, 1}}}, []string{"late 18 Last bus fresh"}},
		"next season":          {morning.AddDate(0, 0, 1), map[string][]visit{"loop": {{12, 1}}}, []string{"loop 19 Campus fresh"}},
		"without predictions":  {morning.AddDate(0, 0, 1), nil, []string{"loop 19 Campus scheduled", "loop 19 Downtown scheduled", "bare 19 ? scheduled", "late 19 Last bus scheduled"}},
		"no schedule for date": {time.Date(2036, 3, 1, 9, 50, 0, 0, loc), map[string][]visit{"loop": {{12, 1}}}, []string{"loop ? ? fresh"}},
	} {
		s.Now = func() time.Time { return c.now }
		var entities []*gtfs.FeedEntity
		for trip, visits := range c.predicted {
			u := &gtfs.TripUpdate{Trip: &gtfs.TripDescriptor{TripId: proto.String(trip)}}
			for _, v := range visits {
				st := &gtfs.TripUpdate_StopTimeUpdate{StopId: proto.String("signs"), Arrival: &gtfs.TripUpdate_StopTimeEvent{Time: proto.Int64(c.now.Unix() + int64(v.minutes)*60)}}
				if v.sequence > 0 {
					st.StopSequence = proto.Uint32(uint32(v.sequence))
				}
				u.StopTimeUpdate = append(u.StopTimeUpdate, st)
			}
			entities = append(entities, &gtfs.FeedEntity{Id: proto.String(trip), TripUpdate: u})
		}
		id := processTripUpdates(t, s, ns+name, entities...)
		if _, e := s.DB.Exec(ctx, "INSERT INTO feed_state(ns,feed,generation,source_time,hash) VALUES('live','trips',$1,$2,'test') ON CONFLICT(ns,feed) DO UPDATE SET generation=$1,source_time=$2", id, c.now.Unix()); e != nil {
			t.Fatal(e)
		}
		w := httptest.NewRecorder()
		(&API{Store: s}).ServeHTTP(w, httptest.NewRequest("GET", "/v1/departures?stop=signs", nil))
		var x Departures
		if e := json.Unmarshal(w.Body.Bytes(), &x); e != nil {
			t.Fatal(name, w.Body.String())
		}
		show := func(v *string) string {
			if v == nil {
				return "?"
			}
			return *v
		}
		var got []string
		for _, d := range x.Departures {
			got = append(got, strings.Join([]string{d.Trip, show(d.Route), show(d.Headsign), d.Kind}, " "))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q want %q", name, got, c.want)
		}
	}
}

func TestReimportedScheduleIsNewestAgain(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	loc, _ := time.LoadLocation("America/Los_Angeles")
	first, second := gtfsZip(t, "20330101", "20330301", "08:00:00"), gtfsZip(t, "20330102", "20330301", "08:00:00")
	for _, c := range []struct {
		raw  []byte
		want string
	}{{first, "day-20330101"}, {second, "day-20330102"}, {first, "day-20330101"}} {
		if _, e := s.ImportSchedule(ctx, c.raw); e != nil {
			t.Fatal(e)
		}
		got, e := s.Scheduled(ctx, "changeover", 1, time.Date(2033, 1, 10, 7, 0, 0, 0, loc))
		if e != nil || len(got) != 1 || got[0].Trip != c.want {
			t.Fatalf("got %v (%v), want %s", got, e, c.want)
		}
	}
}

func TestScheduleWithoutStopTimesIsRefused(t *testing.T) {
	s, _ := setup(t)
	full := gtfsZip(t, "20340101", "20340301", "08:00:00")
	r, e := zip.NewReader(bytes.NewReader(full), int64(len(full)))
	if e != nil {
		t.Fatal(e)
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, f := range r.File {
		if f.Name == "stop_times.txt" {
			continue
		}
		if e = z.Copy(f); e != nil {
			t.Fatal(e)
		}
	}
	if e = z.Close(); e != nil {
		t.Fatal(e)
	}
	if id, e := s.ImportSchedule(context.Background(), b.Bytes()); e == nil {
		t.Fatalf("imported %s", id)
	}
}

func FuzzParseTime(f *testing.F) {
	for _, s := range []string{"00:00:00", "24:05:00", "167:59:59", "1:2", "a:b:c"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, e := ParseTime(s)
		if e == nil && (v < 0 || v >= 604800) {
			t.Fatal(v)
		}
	})
}

func TestSeedBenchRefusesNonBenchDatabase(t *testing.T) {
	s, _ := setup(t)
	if _, e := s.SeedBench(context.Background(), 10, 1, time.Now()); e == nil || !strings.Contains(e.Error(), "_bench") {
		t.Fatal(e)
	}
}

func TestProcessRealMetroTripsStoresArrivals(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	raw, e := os.ReadFile("../../fixtures/metro-trips.pb")
	if e != nil {
		t.Fatal(e)
	}
	m, e := Decode(raw)
	if e != nil {
		t.Fatal(e)
	}
	at := time.Unix(int64(m.Header.GetTimestamp()), 0)
	s.Now = func() time.Time { return at }
	id := process(t, s, ns, raw)
	var rows, stops int
	if e = s.DB.QueryRow(ctx, "SELECT count(*),count(DISTINCT stop) FROM observations WHERE generation=$1", id).Scan(&rows, &stops); e != nil {
		t.Fatal(e)
	}
	if rows != 2026 || stops != 476 {
		t.Fatal(rows, stops)
	}
}

func processTripUpdates(t *testing.T, s *Store, ns string, entities ...*gtfs.FeedEntity) int64 {
	t.Helper()
	b, err := proto.Marshal(&gtfs.FeedMessage{
		Header: &gtfs.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(s.Now().Unix()))},
		Entity: entities,
	})
	if err != nil {
		t.Fatal(err)
	}
	return process(t, s, ns, b)
}

func TestProcessStopTimeEvents(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	now := time.Now()
	s.Now = func() time.Time { return now }
	ev := func(at int64) *gtfs.TripUpdate_StopTimeEvent {
		return &gtfs.TripUpdate_StopTimeEvent{Time: proto.Int64(at)}
	}
	skipped := gtfs.TripUpdate_StopTimeUpdate_SKIPPED
	noData := gtfs.TripUpdate_StopTimeUpdate_NO_DATA
	base := now.Unix()
	stops := []*gtfs.TripUpdate_StopTimeUpdate{
		{StopId: proto.String("arrival-only"), Arrival: ev(base + 60)},
		{StopId: proto.String("both"), Arrival: ev(base + 100), Departure: ev(base + 120)},
		{StopId: proto.String("skipped"), Arrival: ev(base + 200), Departure: ev(base + 210), ScheduleRelationship: &skipped},
		{StopId: proto.String("no-data"), Arrival: ev(base + 300), Departure: ev(base + 310), ScheduleRelationship: &noData},
		{StopId: proto.String("delay-only"), Departure: &gtfs.TripUpdate_StopTimeEvent{Delay: proto.Int32(30)}},
	}
	id := processTripUpdates(t, s, ns, &gtfs.FeedEntity{
		Id:         proto.String("e"),
		TripUpdate: &gtfs.TripUpdate{Trip: &gtfs.TripDescriptor{TripId: proto.String("t")}, StopTimeUpdate: stops},
	})
	rows, e := s.DB.Query(ctx, "SELECT stop,predicted FROM observations WHERE generation=$1 ORDER BY sequence", id)
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var stop string
		var at int64
		if e = rows.Scan(&stop, &at); e != nil {
			t.Fatal(e)
		}
		got[stop] = at
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	want := map[string]int64{"arrival-only": base + 60, "both": base + 120}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDeparturesLimitSkipsPastPredictions(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	now := time.Now()
	s.Now = func() time.Time { return now }
	stop := "limit-past-stop"
	base := now.Unix()
	up := func(trip string, at int64) *gtfs.FeedEntity {
		return &gtfs.FeedEntity{
			Id: proto.String(trip),
			TripUpdate: &gtfs.TripUpdate{
				Trip: &gtfs.TripDescriptor{TripId: proto.String(trip)},
				StopTimeUpdate: []*gtfs.TripUpdate_StopTimeUpdate{{
					StopId: proto.String(stop), Arrival: &gtfs.TripUpdate_StopTimeEvent{Time: proto.Int64(at)},
				}},
			},
		}
	}
	id := processTripUpdates(t, s, ns, up("past", base-60), up("current", base), up("future", base+300))
	if _, e := s.DB.Exec(ctx, "INSERT INTO feed_state(ns,feed,generation,source_time,hash) VALUES('live','trips',$1,$2,'test') ON CONFLICT(ns,feed) DO UPDATE SET generation=$1,source_time=$2", id, base); e != nil {
		t.Fatal(e)
	}
	api := &API{Store: s, Cache: true}
	checkNext := func(trip string) {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", "/v1/departures?stop="+stop+"&limit=1", nil))
		var x Departures
		if e := json.Unmarshal(w.Body.Bytes(), &x); e != nil || w.Code != 200 || len(x.Departures) != 1 || x.Departures[0].Trip != trip || x.Departures[0].Kind != "fresh" {
			t.Fatalf("want next trip %s, got %s", trip, w.Body.String())
		}
	}
	checkNext("current")
	now = now.Add(time.Second)
	checkNext("future")
}
