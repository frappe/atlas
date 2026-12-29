-- title: Possible intrusion on a host
-- description: Someone changed SSH keys, accounts or services on a host, ran a program from a temporary folder, used a new SSH key, or stopped the audit or security agent.
-- severity: High
-- resource_type: Metal Host
-- runbook_url: https://github.com/frappe/atlas/blob/develop/beacon/runbooks/host-intrusion.md
-- interval: 60
-- pending_for: 60
-- resolve_after: 300
-- One alert for each host and kind of change, for 1 hour. The audit rules of the host name what changed.
SELECT resource_id, concat(kind, ':', audit_rule) AS alert_key, toFloat64(count()) AS value,
       multiIf(kind = 'audit_disabled', concat(any(user), ' turned the audit off'),
               kind = 'temporary_program', concat(any(user), ' ran ', arrayStringConcat(groupUniqArray(3)(program), ', ')),
               concat(any(user), ' changed ', arrayStringConcat(groupUniqArray(3)(paths), ', '), ' with ', any(program))) AS detail,
       if(audit_rule IN ('systemd_units', 'cron'), 'Medium', 'High') AS severity
FROM (
    SELECT resource_id, attributes['event'] AS event, any(attributes['kind']) AS kind, any(attributes['rule']) AS audit_rule, any(attributes['user']) AS user,
           any(attributes['program']) AS program, any(attributes['paths']) AS paths, any(attributes['session']) AS session
    FROM datum.logs
    WHERE product = 'metal' AND service = 'audit' AND source = 'file' AND ts > now() - INTERVAL 1 HOUR
    GROUP BY resource_id, event
)
-- The install of the Datum agent adds the vector user to its groups again and writes its unit file, in one SSH session.
WHERE NOT ((program LIKE '%/usermod' OR paths IN ('/etc/systemd/system/vector.service.d', '/etc/systemd/system/vector.service.d/datum.conf'))
    AND (resource_id, session) IN (
        SELECT resource_id, attributes['session'] AS session
        FROM datum.logs
        WHERE product = 'metal' AND service = 'audit' AND source = 'file' AND ts > now() - INTERVAL 2 HOUR
          AND session NOT IN ('', '4294967295')
        GROUP BY resource_id, session
        HAVING countIf(attributes['program'] LIKE '%/usermod') > 0 AND countIf(attributes['paths'] = '/etc/systemd/system/vector.service.d/datum.conf') > 0))
GROUP BY resource_id, kind, audit_rule
UNION ALL
-- A key or an address that opened no host in the 30 days that Datum keeps. A region without 7 days of sign-ins has no history to compare.
SELECT argMin(resource_id, ts), concat('sign-in:', credential), toFloat64(count()), concat(argMin(user, ts), ' signed in with the new ', if(startsWith(credential, 'SHA256:'), 'key ', 'address '), credential), 'High'
FROM (
    SELECT ts, resource_id, attributes['user'] AS user, arrayJoin([attributes['key'], attributes['address']]) AS credential
    FROM datum.logs
    WHERE product = 'metal' AND service = 'sshd' AND level = 'info' AND ts > now() - INTERVAL 30 DAY AND attributes['kind'] = 'ssh_sign_in'
)
WHERE credential != ''
GROUP BY credential
HAVING min(ts) > now() - INTERVAL 1 HOUR
   AND (SELECT min(ts) FROM datum.logs WHERE product = 'metal' AND service = 'sshd' AND level = 'info') < now() - INTERVAL 7 DAY
UNION ALL
SELECT resource_id, concat('failed-sign-in:', attributes['address']), toFloat64(count()), concat(toString(count()), ' failed SSH sign-ins from ', attributes['address'], ' in 15 min (limit 20)'), 'Medium'
FROM datum.logs
WHERE product = 'metal' AND service = 'sshd' AND level = 'warning' AND ts > now() - INTERVAL 15 MINUTE AND attributes['kind'] = 'ssh_sign_in_failed'
GROUP BY resource_id, attributes['address']
HAVING count() >= 20
UNION ALL
-- metald sends the state of each unit that systemd has loaded, also while the Datum agent is stopped.
SELECT resource_id, concat('stopped:', unit), 1, concat(unit, ' is ', state), 'High'
FROM (
    SELECT resource_id, replaceOne(labels['unit'], '.service', '') AS unit, argMax(labels['state'], ts) AS state
    FROM datum.samples_recent
    WHERE metric = 'system_systemd_unit_state' AND value > 0 AND ts > now() - INTERVAL 5 MINUTE
      AND labels['unit'] IN ('auditd.service', 'wazuh-agent.service', 'vector.service')
    GROUP BY resource_id, unit
)
WHERE state NOT IN ('active', 'reloading')
