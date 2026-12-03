-- title: Sleepy host memory stays full
-- description: A sleepy host stays above 80% memory use. Rebalance cannot move enough VMs away, so wakes can wait for memory.
-- severity: High
-- resource_type: Metal Host
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/sleepy-host-pressured.md
-- charts: host-memory, host-vm-health
-- interval: 300
-- pending_for: 1800
-- resolve_after: 1800
-- Rebalance moves VMs from a sleepy host above 80%, so 30 min above it means it found no destination. Over 90% pages.
-- Disk use has its own rule, host-pool-capacity. Atlas republishes a host sample for 1 h, so only samples under 2 min old count.
SELECT m.server AS resource_id, '' AS alert_key, m.used AS value,
       concat('memory is ', toString(round(m.used)), '% used (limit 80%)') AS detail,
       if(m.used > 90, 'High', 'Medium') AS severity
FROM (
    SELECT labels['server'] AS server,
           100 * (1 - sumIf(value, labels['kind'] = 'available') / nullIf(sumIf(value, labels['kind'] = 'total'), 0)) AS used
    FROM datum.latest_value(metric = 'atlas_host_memory_bytes', window = 900)
    WHERE resource_id = 'atlas'
    GROUP BY server
) AS m
INNER JOIN (
    SELECT labels['server'] AS server, argMax(labels['sleepy'], last_ts) AS sleepy
    FROM datum.latest_value(metric = 'atlas_metal_server_info', window = 900)
    WHERE resource_id = 'atlas'
    GROUP BY server
) AS i ON i.server = m.server
WHERE i.sleepy = 'true' AND m.used > 80
  AND m.server IN (
    SELECT labels['server'] AS server
    FROM datum.latest_value(metric = 'atlas_host_sync_age_seconds', window = 900)
    WHERE resource_id = 'atlas' AND value <= 120
  )
