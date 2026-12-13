-- title: metald cannot apply VM changes
-- description: metald cannot apply VM changes on the host. VM actions on it fail.
-- severity: High
-- resource_type: Metal Host
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/metald-unhealthy.md
-- charts: host-metald-loops, host-vm-health
-- interval: 60
-- pending_for: 300
-- resolve_after: 300
-- A stalled loop, an old pending change or failing VMs mean metald does not apply VM changes. The image loop runs each hour.
SELECT resource_id, concat('stalled:', loop) AS alert_key, age AS value,
       concat('the ', loop, ' loop did not run for ', toString(round(age / 60)), ' min (limit ', if(loop = 'image', '120 min', '10 min'), ')') AS detail,
       'High' AS severity
FROM (
    SELECT resource_id, labels['loop'] AS loop, toUnixTimestamp(now()) - value AS age
    FROM datum.latest_value(metric = 'metal_reconciler_last_pass_timestamp_seconds', window = 900)
)
WHERE age > if(loop = 'image', 7200, 600)
UNION ALL
SELECT resource_id, 'pending-change', value,
       concat('a VM change is waiting for ', toString(round(value / 60)), ' min (limit 10 min)'), 'High'
FROM datum.latest_value(metric = 'metal_vm_oldest_pending_seconds', window = 300)
WHERE value > 600
UNION ALL
SELECT resource_id, 'failing-vms', value, concat(toString(value), ' VMs have a metald error'), 'High'
FROM datum.latest_value(metric = 'metal_vm_failing', window = 300)
WHERE value > 0
