CREATE TABLE IF NOT EXISTS schema_versions(version integer PRIMARY KEY);
CREATE TABLE IF NOT EXISTS schedules(id text PRIMARY KEY, timezone text NOT NULL, raw bytea NOT NULL, imported_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS routes(version text REFERENCES schedules(id), id text, name text NOT NULL, PRIMARY KEY(version,id));
CREATE TABLE IF NOT EXISTS stops(version text REFERENCES schedules(id), id text, name text NOT NULL, PRIMARY KEY(version,id));
CREATE TABLE IF NOT EXISTS calendars(version text REFERENCES schedules(id), id text, start_date date NOT NULL, end_date date NOT NULL, weekdays boolean[] NOT NULL CHECK(array_length(weekdays,1)=7), PRIMARY KEY(version,id), CHECK(end_date>=start_date));
CREATE TABLE IF NOT EXISTS calendar_dates(version text, service text, date date, added boolean NOT NULL, PRIMARY KEY(version,service,date), FOREIGN KEY(version,service) REFERENCES calendars(version,id));
CREATE TABLE IF NOT EXISTS trips(version text, id text, route text NOT NULL, service text NOT NULL, PRIMARY KEY(version,id), FOREIGN KEY(version,route) REFERENCES routes(version,id), FOREIGN KEY(version,service) REFERENCES calendars(version,id));
CREATE TABLE IF NOT EXISTS stop_times(version text, trip text, stop text NOT NULL, sequence integer CHECK(sequence>=0), departure integer NOT NULL CHECK(departure>=0 AND departure<604800), PRIMARY KEY(version,trip,sequence), FOREIGN KEY(version,trip) REFERENCES trips(version,id), FOREIGN KEY(version,stop) REFERENCES stops(version,id));
-- Built while nothing the API reads or writes is locked.
CREATE INDEX IF NOT EXISTS stop_times_stop ON stop_times(version,stop);
-- Behind a long prune, give up instead of making the API queue behind this migration.
SET LOCAL lock_timeout = '5s';
CREATE TABLE IF NOT EXISTS captures(id bigserial PRIMARY KEY, ns text NOT NULL, feed text NOT NULL, hash text NOT NULL, raw bytea NOT NULL, source_time bigint, fetched_at timestamptz NOT NULL, schedule text REFERENCES schedules(id), decoder text NOT NULL DEFAULT 'gtfs-bindings-v1.0.0', UNIQUE(ns,feed,hash));
CREATE TABLE IF NOT EXISTS fetches(id bigserial PRIMARY KEY,capture bigint NOT NULL REFERENCES captures(id), fetched_at timestamptz NOT NULL);
CREATE TABLE IF NOT EXISTS jobs(id bigserial PRIMARY KEY,capture bigint NOT NULL UNIQUE REFERENCES captures(id),state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','running','done','failed','quarantined')), token bigint NOT NULL DEFAULT 0, attempts integer NOT NULL DEFAULT 0, lease_until timestamptz, available_at timestamptz NOT NULL DEFAULT now(), error text);
CREATE TABLE IF NOT EXISTS feed_state(ns text,feed text,generation bigint REFERENCES captures(id),source_time bigint,hash text, PRIMARY KEY(ns,feed));
CREATE TABLE IF NOT EXISTS observations(generation bigint REFERENCES captures(id),entity text,sequence integer,trip text NOT NULL,stop text NOT NULL,predicted bigint,event_time bigint,PRIMARY KEY(generation,entity,sequence));
CREATE TABLE IF NOT EXISTS outcomes(capture bigint PRIMARY KEY REFERENCES captures(id),outcome text NOT NULL,processed_at timestamptz NOT NULL);
CREATE INDEX IF NOT EXISTS observations_stop ON observations(stop,predicted,generation);
CREATE INDEX IF NOT EXISTS captures_history ON captures(ns,fetched_at,id);
CREATE INDEX IF NOT EXISTS job_claim ON jobs(state,available_at,lease_until);
CREATE OR REPLACE FUNCTION next_capture_id() RETURNS bigint LANGUAGE sql VOLATILE AS $$ SELECT setval('captures_id_seq', greatest(nextval('captures_id_seq'), (extract(epoch FROM clock_timestamp())*1000000)::bigint)) $$;
ALTER TABLE captures ALTER COLUMN id SET DEFAULT next_capture_id();
INSERT INTO schema_versions VALUES(1) ON CONFLICT DO NOTHING;
INSERT INTO schema_versions VALUES(2) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS activity(install uuid, week date CHECK(extract(isodow FROM week)=1), PRIMARY KEY(install,week));
CREATE TABLE IF NOT EXISTS activity_excluded(install uuid PRIMARY KEY);
INSERT INTO schema_versions VALUES(3) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS activity_excluded_codes(code text PRIMARY KEY CHECK(code ~ '^[0-9a-f]{8}$'));
INSERT INTO activity_excluded_codes SELECT left(install::text,8) FROM activity_excluded ON CONFLICT DO NOTHING;
INSERT INTO schema_versions VALUES(4) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS room_feedback(id bigserial PRIMARY KEY, received_at timestamptz NOT NULL, place text NOT NULL CHECK(place ~ '^[a-z0-9-]{1,80}$'), kind text NOT NULL CHECK(kind IN ('easy','unclear','tip','missing')), message text CHECK(message IS NULL OR char_length(message) BETWEEN 1 AND 280), reviewed_at timestamptz);
CREATE INDEX IF NOT EXISTS room_feedback_received ON room_feedback(received_at);
INSERT INTO schema_versions VALUES(5) ON CONFLICT DO NOTHING;
INSERT INTO schema_versions VALUES(6) ON CONFLICT DO NOTHING;
-- NULL in a schedule imported before version 7. The check keeps later starts from locking the table.
DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid='stop_times'::regclass AND attname='headsign') THEN ALTER TABLE stop_times ADD COLUMN headsign text; END IF; END $$;
-- METRO publishes a schedule before it takes effect, so each service date uses the newest import that covers it.
CREATE OR REPLACE FUNCTION schedule_on(day date) RETURNS text LANGUAGE plpgsql STABLE AS $$ BEGIN RETURN (SELECT id FROM schedules s WHERE EXISTS (SELECT 1 FROM calendars WHERE version=s.id AND day BETWEEN start_date AND end_date) OR EXISTS (SELECT 1 FROM calendar_dates WHERE version=s.id AND date=day AND added) ORDER BY imported_at DESC,id LIMIT 1); END $$;
INSERT INTO schema_versions VALUES(7) ON CONFLICT DO NOTHING;
