-- title: Atlas access changed
-- description: Someone changed a script or user access in Atlas, used its System Console, or tries to sign in many times.
-- severity: High
-- resource_type: Atlas
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/atlas-security.md
-- interval: 60
-- pending_for: 60
-- resolve_after: 300
-- One alert for each script, user or address, for 1 hour. A new or changed server script pages, because it runs code in Atlas. Atlas itself creates the tenant users.
-- Atlas can send a line again after a failed push, so each event counts one time.
SELECT 'atlas' AS resource_id, alert_key, toFloat64(count()) AS value, any(summary) AS detail, any(alert_severity) AS severity
FROM (
    SELECT attributes['event'] AS event, any(attributes['kind']) AS kind, any(attributes['user']) AS user, any(attributes['target']) AS target,
           multiIf(startsWith(target, 'Server Script '), concat('script:', target), kind = 'system_console', concat('console:', user), concat('access:', target)) AS alert_key,
           if(startsWith(target, 'Server Script '), 'High', 'Medium') AS alert_severity,
           if(kind = 'system_console', concat(user, ' used the System Console'), concat(user, if(kind = 'record_created', ' created ', ' changed '), target)) AS summary
    FROM datum.logs
    WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND ts > now() - INTERVAL 1 HOUR
      AND (attributes['kind'] = 'system_console'
           OR (attributes['kind'] IN ('record_created', 'record_changed') AND startsWith(attributes['target'], 'Server Script '))
           OR (attributes['kind'] = 'record_created' AND startsWith(attributes['target'], 'User ') AND NOT match(attributes['target'], '^User tenant-([0-9]+|all)@atlas[.]local$'))
           OR (attributes['kind'] = 'record_changed' AND startsWith(attributes['target'], 'User ') AND has(splitByString(', ', attributes['fields']), 'roles')))
    GROUP BY event
)
GROUP BY alert_key
UNION ALL
SELECT 'atlas', concat('sign-in:', address), toFloat64(sum(failures)), concat(toString(sum(failures)), ' failed sign-ins from ', address, ' in 15 min (limit 20)'), 'Medium'
FROM (
    SELECT attributes['address'] AS address, max(toUInt64OrZero(attributes['count'])) AS failures
    FROM datum.logs
    WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND ts > now() - INTERVAL 15 MINUTE
      AND attributes['kind'] = 'request_login_failed'
    GROUP BY address, attributes['event']
)
GROUP BY address
HAVING sum(failures) >= 20
