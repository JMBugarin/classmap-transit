-- One row per finished UTC day, because retention deletes the polls after 7 days.
SET timezone = 'UTC';
SET client_min_messages = warning;
CREATE TABLE IF NOT EXISTS feed_days(day date PRIMARY KEY, published integer NOT NULL, fresh_seconds integer NOT NULL, within_15_min_seconds integer NOT NULL);
-- least and greatest skip NULL, so a day without predictions needs the filters.
INSERT INTO feed_days
SELECT day, count(at) FILTER (WHERE at >= day),
  coalesce(sum(extract(epoch FROM greatest('0', least(next, source + interval '90 seconds', day + interval '1 day') - greatest(at, day)))) FILTER (WHERE at IS NOT NULL), 0),
  coalesce(sum(extract(epoch FROM greatest('0', least(next, source + interval '15 minutes', day + interval '1 day') - greatest(at, day)))) FILTER (WHERE at IS NOT NULL), 0)
FROM generate_series(date_trunc('day', now()) - interval '6 days', date_trunc('day', now()) - interval '1 day', interval '1 day') day
LEFT JOIN (
  SELECT processed_at AS at, to_timestamp(source_time) AS source, lead(processed_at, 1, 'infinity') OVER (ORDER BY processed_at) AS next
  FROM outcomes JOIN captures ON id = capture
  WHERE ns = 'live' AND feed = 'trips' AND outcome = 'published'
) published ON at < day + interval '1 day' AND next > day
GROUP BY day
ON CONFLICT DO NOTHING;
