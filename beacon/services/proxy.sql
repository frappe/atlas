-- title: Proxy
-- description: The proxies answer the requests for sites.
-- scope: Region
-- slo_target: 99.9
-- sla_target: 99.5
-- sort_order: 3
-- major_outage_below: 50
-- Proxies share the traffic, so one proxy of three down gives about 67%. That is a Partial Outage. Two down is Major.
-- Atlas probes /healthz of each active proxy node each minute and sends atlas_service_healthy. It passes while OpenResty answers and holds its routes, also when the proxy control has no quorum.
-- The 5xx that the proxy answers tell about the sites: 503 for a site that is not active, 504 for a site that does not answer. So they do not count.
SELECT node AS resource_id,
       toInt64(argMax(value, ts) = 1) AS good,
       toInt64(1) AS valid,
       max(ts) AS last_ts
FROM (
    SELECT labels['node'] AS node, value, ts
    FROM datum.samples_recent
    WHERE metric = 'atlas_service_healthy' AND resource_id = 'atlas' AND labels['service'] = 'proxy' AND ts > now() - INTERVAL 10 MINUTE
)
GROUP BY node
