-- title: Hosts running out of capacity
-- description: The hosts of one pool have little free CPU, memory or storage. New VMs and moves can soon find no host.
-- severity: High
-- resource_type: Atlas
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/host-pool-running-out.md
-- charts: atlas-host-capacity
-- interval: 900
-- pending_for: 3600
-- resolve_after: 86400
-- A pool is the running hosts, out of maintenance, of one kind (sleepy or regular) and one architecture, as placement picks them.
-- Atlas republishes a host sample for 1 h, so only samples under 2 min old count, as in placement.
-- Over 75% used for 1 h is Medium, so there is time to add a host. Over 90% pages. The alert stays open for 1 day after
-- it clears, so a pool near the limit notifies at most once a day.
SELECT 'atlas' AS resource_id, concat(pool, '-', architecture, '-', resource) AS alert_key, used AS value,
       concat(pool, ' ', architecture, ' hosts: ', resource, ' ', toString(round(used)), '% used on ', toString(hosts),
              ' hosts (limit 75%)') AS detail,
       if(used > 90, 'High', 'Medium') AS severity
FROM (
    SELECT if(i.sleepy = 'true', 'sleepy', 'regular') AS pool, i.architecture AS architecture,
           multiIf(c.metric = 'atlas_host_cpu_millicores', 'cpu', c.metric = 'atlas_host_memory_bytes', 'memory', 'storage') AS resource,
           100 * (1 - sumIf(c.value, c.kind = 'available') / nullIf(sumIf(c.value, c.kind = 'total'), 0)) AS used,
           uniqExact(c.server) AS hosts
    FROM (
        SELECT 'atlas_host_cpu_millicores' AS metric, labels['server'] AS server, labels['kind'] AS kind, value
        FROM datum.latest_value(metric = 'atlas_host_cpu_millicores', window = 900) WHERE resource_id = 'atlas'
        UNION ALL
        SELECT 'atlas_host_memory_bytes', labels['server'], labels['kind'], value
        FROM datum.latest_value(metric = 'atlas_host_memory_bytes', window = 900) WHERE resource_id = 'atlas'
        UNION ALL
        SELECT 'atlas_host_storage_bytes', labels['server'], labels['kind'], value
        FROM datum.latest_value(metric = 'atlas_host_storage_bytes', window = 900) WHERE resource_id = 'atlas'
    ) AS c
    INNER JOIN (
        SELECT labels['server'] AS server, argMax(labels['sleepy'], last_ts) AS sleepy,
               argMax(labels['architecture'], last_ts) AS architecture, argMax(labels['status'], last_ts) AS status,
               argMax(labels['maintenance'], last_ts) AS maintenance
        FROM datum.latest_value(metric = 'atlas_metal_server_info', window = 900)
        WHERE resource_id = 'atlas'
        GROUP BY server
    ) AS i ON i.server = c.server
    WHERE i.status = 'Running' AND i.maintenance != 'true'
      AND c.server IN (
        SELECT labels['server'] AS server
        FROM datum.latest_value(metric = 'atlas_host_sync_age_seconds', window = 900)
        WHERE resource_id = 'atlas' AND value <= 120
      )
    GROUP BY pool, architecture, resource
)
WHERE used > 75
