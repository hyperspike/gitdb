#!/bin/sh
# Nightly base backups on whichever member leads (M4.B3), retained for pg_backup_retention.
# WAL is archived continuously by archive_command. Development only: production runs this as
# a scheduled job against the primary.
#
#   PG_BACKUP_EVERY      seconds between base backups (default 86400)
#   PG_BACKUP_RETENTION  how far back to keep, as date(1) understands it (default "30 days")
set -u
every="${PG_BACKUP_EVERY:-86400}"
retention="${PG_BACKUP_RETENTION:-30 days}"
data=/var/lib/postgresql/data/pgdata
last=0
sleep 30
while :; do
	if python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8008/primary')" 2>/dev/null; then
		now=$(date +%s)
		# The first backup of a fresh bucket goes at once; then every $every seconds.
		if [ "$last" -eq 0 ] && ! gitdb-walg backup-list 2>/dev/null | grep -q base_; then last=1; fi
		if [ "$last" -le 1 ] || [ $((now - last)) -ge "$every" ]; then
			if gitdb-walg backup-push "$data"; then
				last=$now
				gitdb-walg delete before FIND_FULL "$(date -u -d "-$retention" +%Y-%m-%dT%H:%M:%SZ)" --confirm || true
			fi
		fi
	fi
	sleep 60
done
