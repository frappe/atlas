-- title: Atlas cannot sync the host
-- description: Atlas cannot sync the host, so VM changes do not reach it. metald still reports.
-- severity: High
-- resource_type: Metal Host
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/atlas-cannot-sync-host.md
-- charts: host-sync-age, atlas-host-sync-age
-- interval: 60
-- pending_for: 300
-- resolve_after: 120
-- depends_on: atlas-silent, atlas-api-errors, atlas-api-unreachable
-- Start from the Running hosts that Atlas lists, so a host whose sync series stops stays in alert.
SELECT h.server AS resource_id, '' AS alert_key, ifNull(s.age, -1) AS value,
       concat(if(value < 0, 'no host sync reported', concat('no host sync for ', toString(round(value)), ' s (limit 300 s)')),
              ', metald still reports') AS detail
FROM (
    SELECT labels['server'] AS server, argMax(labels['status'], ts) AS status
    FROM datum.samples_recent
    WHERE metric = 'atlas_metal_server_info' AND resource_id = 'atlas' AND ts > now() - INTERVAL 10 MINUTE
    GROUP BY server
) AS h
LEFT JOIN (
    SELECT labels['server'] AS server, argMax(value, ts) AS age
    FROM datum.samples_recent
    WHERE metric = 'atlas_host_sync_age_seconds' AND resource_id = 'atlas' AND ts > now() - INTERVAL 10 MINUTE
    GROUP BY server
) AS s ON s.server = h.server
LEFT JOIN (
    SELECT resource_id, max(ts) AS last_ts
    FROM datum.samples_recent
    WHERE metric = 'metal_build_info' AND ts > now() - INTERVAL 15 MINUTE
    GROUP BY resource_id
) AS m ON m.resource_id = h.server
WHERE h.status = 'Running' AND (s.age IS NULL OR s.age > 300) AND m.last_ts >= now() - INTERVAL 5 MINUTE
SETTINGS join_use_nulls = 1
