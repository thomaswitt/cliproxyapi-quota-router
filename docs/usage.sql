-- Local calendar days, including today. Totals cover observed proxy executions only.
WITH daily AS (
  SELECT date(bucket * 300, 'unixepoch', 'localtime') AS day,
         provider, model, success, failed, missing_tokens,
         input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens,
         total_tokens, session_switches
  FROM usage_5m
  WHERE bucket >= CAST(strftime('%s', 'now', 'localtime', 'start of day', '-6 days', 'utc') AS INTEGER) / 300
)
SELECT day, provider, model, sum(success) AS ok, sum(failed) AS failed,
       sum(input_tokens) AS input, sum(output_tokens) AS output,
       sum(cache_read_tokens) AS cache_read, sum(cache_creation_tokens) AS cache_write,
       sum(total_tokens) AS total, sum(missing_tokens) AS missing,
       sum(session_switches) AS switches
FROM daily
GROUP BY day, provider, model
ORDER BY day DESC, total DESC;
