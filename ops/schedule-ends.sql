-- The last day that imported schedules cover without a gap, counting from today. Yesterday if today is not covered.
SELECT coalesce(min(day) - 1, (now() AT TIME ZONE 'America/Los_Angeles')::date + 400)
FROM (SELECT (now() AT TIME ZONE 'America/Los_Angeles')::date + n AS day FROM generate_series(0, 400) n) days
WHERE NOT EXISTS (SELECT 1 FROM calendars WHERE day BETWEEN start_date AND end_date)
  AND NOT EXISTS (SELECT 1 FROM calendar_dates WHERE date = day AND added);
