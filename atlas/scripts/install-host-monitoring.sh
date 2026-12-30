#!/usr/bin/env bash

set -eu

if ! command -v smartctl >/dev/null; then
	echo "==> install smartmontools"
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends smartmontools
fi

# --syslog enables RAID monitoring without a mail address.
if command -v mdadm >/dev/null && grep -q '^md' /proc/mdstat; then
	install -d /etc/systemd/system/mdmonitor.service.d /etc/systemd/system/mdmonitor-oneshot.service.d
	printf '[Service]\nExecStart=\nExecStart=/usr/sbin/mdadm --monitor --scan --syslog\n' > /etc/systemd/system/mdmonitor.service.d/syslog.conf
	printf '[Service]\nExecStart=\nExecStart=/usr/sbin/mdadm --monitor --oneshot --scan --syslog\n' > /etc/systemd/system/mdmonitor-oneshot.service.d/syslog.conf
	systemctl daemon-reload
	systemctl reset-failed mdmonitor.service mdmonitor-oneshot.service
	systemctl restart mdmonitor.service
fi

if ! command -v auditctl >/dev/null; then
	echo "==> install auditd"
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends auditd
	# Keep up to 1 GB of history. The default is 40 MB, less than a day of a busy host.
	sed -i -e 's/^max_log_file = .*/max_log_file = 50/' -e 's/^num_logs = .*/num_logs = 20/' /etc/audit/auditd.conf
	auditctl --signal reload
fi

# The host-intrusion rule of Beacon reads the keys (-k). A host with its own rules keeps them, because the kernel refuses a rule that it already has.
if ! grep -rqs --exclude=atlas.rules -- '-k root_ssh' /etc/audit/rules.d; then
	cat > /etc/audit/rules.d/atlas.rules <<-'RULES'
		-w /root/.ssh/ -p wa -k root_ssh
		-w /etc/passwd -p wa -k identity
		-w /etc/shadow -p wa -k identity
		-w /etc/group -p wa -k identity
		-w /etc/gshadow -p wa -k identity
		-w /etc/security/opasswd -p wa -k identity
		-w /etc/sudoers -p wa -k scope
		-w /etc/sudoers.d/ -p wa -k scope
		-w /etc/ssh/sshd_config -p wa -k sshd_config
		-w /etc/ssh/sshd_config.d/ -p wa -k sshd_config
		-w /etc/systemd/system/ -p wa -k systemd_units
		-w /etc/cron.d/ -p wa -k cron
		-w /var/spool/cron/ -p wa -k cron
		-a always,exit -F arch=b64 -S execve -F auid=0 -k root_commands
		-a always,exit -F arch=b32 -S execve -F auid=0 -k root_commands
	RULES
	if ! auditctl -l | grep -q root_ssh; then
		augenrules --load
	fi
fi
echo "==> smartmontools, RAID logging and audit rules installed"
