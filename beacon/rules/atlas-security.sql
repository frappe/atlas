-- title: Atlas access changed
-- description: Someone changed a script, user access or the SSH keys of Atlas, ran Python in its System Console, read a secret, used a new address, or tries to sign in many times. Or Atlas stopped sending these events.
-- severity: High
-- resource_type: Atlas
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/atlas-security.md
-- interval: 60
-- pending_for: 60
-- resolve_after: 300
-- One alert for each script, user, address or network, for 1 hour. A new or changed server script pages, because it runs code in Atlas. Atlas itself creates the tenant users. SQL in the System Console only reads.
-- Atlas can send a line again after a failed push, so each event counts one time.
SELECT 'atlas' AS resource_id, alert_key, toFloat64(count()) AS value, any(summary) AS detail, any(alert_severity) AS severity
FROM (
    SELECT attributes['event'] AS event, any(attributes['kind']) AS kind, any(attributes['user']) AS user, any(attributes['target']) AS target,
           multiIf(startsWith(target, 'Server Script '), concat('script:', target), kind = 'system_console', concat('console:', user), concat('access:', target)) AS alert_key,
           if(startsWith(target, 'Server Script '), 'High', 'Medium') AS alert_severity,
           if(kind = 'system_console', concat(user, ' ran Python in the System Console'), concat(user, if(kind = 'record_created', ' created ', ' changed '), target)) AS summary
    FROM datum.logs
    WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND ts > now() - INTERVAL 1 HOUR
      AND ((attributes['kind'] = 'system_console' AND attributes['target'] = 'Python')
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
UNION ALL
SELECT 'atlas', concat('secret:', address), toFloat64(count()), concat(if(max(kind) = 'request_password_read', 'A password was read', 'An API key was made'), ' from ', address), 'Medium'
FROM (
    SELECT attributes['address'] AS address, any(attributes['kind']) AS kind
    FROM datum.logs
    WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND ts > now() - INTERVAL 1 HOUR
      AND attributes['kind'] IN ('request_password_read', 'request_api_key')
    GROUP BY address, attributes['event']
)
GROUP BY address
UNION ALL
-- The user of the bench can enter every host.
SELECT 'atlas', concat('ssh-keys:', attributes['target']), toFloat64(uniqExact(attributes['event'])), concat(attributes['target'], ' changed'), 'High'
FROM datum.logs
WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND ts > now() - INTERVAL 1 HOUR
  AND attributes['kind'] = 'ssh_keys_changed'
GROUP BY attributes['target']
UNION ALL
-- Atlas moves its position each minute, so an old position means that the job or its push fails. The atlas-silent rule covers a stopped Atlas.
SELECT 'atlas', 'events-stopped', value, concat('Atlas sent no security events for ', toString(round(value / 60)), ' min (limit 15 min)'), 'High'
FROM datum.latest_value(metric = 'atlas_security_events_age_seconds', window = 600)
WHERE resource_id = 'atlas' AND value >= 900
UNION ALL
-- A person opened Desk or signed in from a network (/24 for IPv4, /48 for IPv6) that did not do so in the 30 days that Datum keeps. A region without 7 days of events has no history to compare.
SELECT 'atlas', concat('network:', network), toFloat64(count()), concat('Desk or sign-in from the new address ', argMax(address, ts)), 'Medium'
FROM (
    SELECT ts, attributes['address'] AS address, replaceOne(cutIPv6(toIPv6OrDefault(address), 10, 1), '::ffff:', '') AS network
    FROM datum.logs
    WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event' AND level = 'info' AND ts > now() - INTERVAL 30 DAY
      AND attributes['kind'] IN ('request_login', 'request_desk')
)
GROUP BY network
HAVING min(ts) > now() - INTERVAL 1 HOUR
   AND (SELECT min(ts) FROM datum.logs WHERE resource_id = 'atlas' AND product = 'atlas' AND service = 'atlas' AND source = 'event') < now() - INTERVAL 7 DAY
