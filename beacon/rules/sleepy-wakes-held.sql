-- title: Sleepy VM wakes wait for memory
-- description: Sleepy VMs on the host cannot wake, because host memory is short. Their sites do not answer until memory frees.
-- severity: Medium
-- resource_type: Metal Host
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/sleepy-wakes-held.md
-- charts: host-memory, host-vm-health
-- interval: 60
-- pending_for: 60
-- resolve_after: 300
-- Early sleeps usually free memory within seconds, so a wake held for 1 min means they did not.
-- A wake held for 5 min also makes the VM unavailable, and vms-unavailable-on-host pages for many of them.
SELECT h.resource_id AS resource_id, '' AS alert_key, o.value AS value,
       concat(toString(h.value), ' wakes wait for memory, the oldest for ', toString(round(o.value)), ' s (limit 60 s), ',
              toString(ifNull(e.early_sleeps, 0)), ' early sleeps in 10 min') AS detail,
       'Medium' AS severity
FROM datum.latest_value(metric = 'metal_vm_wakes_held', window = 300) AS h
INNER JOIN datum.latest_value(metric = 'metal_vm_oldest_held_wake_seconds', window = 300) AS o ON o.resource_id = h.resource_id
LEFT JOIN (
    SELECT resource_id, sum(increase) AS early_sleeps
    FROM datum.counter_increase(metric = 'metal_vm_early_sleeps_total', window = 600)
    GROUP BY resource_id
) AS e ON e.resource_id = h.resource_id
WHERE h.value > 0 AND o.value > 60
