-- One row per finished UTC day, because retention deletes the polls after 7 days. No row means not measured.
SET timezone = 'UTC';
SET client_min_messages = warning;
SET lock_timeout = '5s';
SET statement_timeout = '1min';
CREATE TABLE IF NOT EXISTS feed_days(day date PRIMARY KEY, published integer NOT NULL, fresh_seconds integer NOT NULL, within_15_min_seconds integer NOT NULL);
-- The hour lets the last polls of a day commit. least and greatest skip NULL, so a day without predictions needs the filters.
INSERT INTO feed_days
SELECT day, count(at) FILTER (WHERE at >= day),
  coalesce(sum(extract(epoch FROM greatest('0', least(next, source + interval '90 seconds', day + interval '1 day') - greatest(at, day)))) FILTER (WHERE at IS NOT NULL), 0),
  coalesce(sum(extract(epoch FROM greatest('0', least(next, source + interval '15 minutes', day + interval '1 day') - greatest(at, day)))) FILTER (WHERE at IS NOT NULL), 0)
FROM date_trunc('day', now() - interval '1 hour') today
CROSS JOIN generate_series(today - interval '6 days', today - interval '1 day', interval '1 day') day
LEFT JOIN (
  SELECT processed_at AS at, to_timestamp(source_time) AS source, lead(processed_at, 1, 'infinity') OVER (ORDER BY processed_at) AS next
  FROM outcomes JOIN captures ON id = capture
  WHERE ns = 'live' AND feed = 'trips' AND outcome = 'published'
) published ON at < day + interval '1 day' AND next > day
-- A restore makes a new database, and the polls between its dump and the restore are lost.
WHERE day > (SELECT modification FROM pg_database, pg_stat_file('base/' || oid || '/PG_VERSION') WHERE datname = current_database())
GROUP BY day
ON CONFLICT DO NOTHING;
