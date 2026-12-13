-- title: VM migrations failed
-- description: A VM migration failed on the host. The VM may stay on the wrong host or stop.
-- severity: Medium
-- resource_type: Metal Host
-- charts: host-vm-operations
-- interval: 300
-- pending_for: 300
-- resolve_after: 3600
SELECT resource_id, '' AS alert_key, toFloat64(sum(failures)) AS value,
       concat(toString(sum(failures)), ' VM migrations failed across ', toString(count()), ' VMs') AS detail,
       mapFromArrays(groupArray(20)(vm_id), groupArray(20)(error_text)) AS affected
FROM (
    SELECT resource_id, attributes['virtual_machine_id'] AS vm_id, count() AS failures,
           left(any(attributes['error']), 100) AS error_text
    FROM datum.logs
    WHERE message = 'migration state changed' AND attributes['to'] = 'failed' AND ts > now() - INTERVAL 1 HOUR
    GROUP BY resource_id, vm_id
)
GROUP BY resource_id
