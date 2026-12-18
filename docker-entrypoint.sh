#!/bin/sh
set -e

# Re-apply git/dolt config on every start so env var changes take effect
# even when the home volume already exists from a previous run.
if [ -n "$GIT_USER" ] && [ -n "$GIT_EMAIL" ]; then
    git config --global user.name "$GIT_USER"
    git config --global user.email "$GIT_EMAIL"
    git config --global credential.helper store
    dolt config --global --add user.name "$GIT_USER"
    dolt config --global --add user.email "$GIT_EMAIL"
fi

if [ ! -f /gt/mayor/town.json ]; then
    echo "Initializing Gas Town workspace at /gt..."
    /app/gastown/gt install /gt --git
else
    echo "Refreshing Gas Town workspace at /gt..."
    /app/gastown/gt install /gt --git --force
fi

# Start the Gas Town daemon (hq-pexn). The entrypoint runs on EVERY container
# start — including crash restarts, `docker restart`, and restart:always — but
# the host boot driver (`gt up` via boot.sh) only runs on a full host boot, so
# without this a restarted container runs headless until something starts the
# daemon. Deliberately non-fatal: a daemon start failure must never abort the
# entrypoint (host-side health monitoring auto-restarts the daemon within
# minutes). `gt daemon start` is workspace-scoped, detaches the daemon, and
# exits non-zero if one is already running — all safe here. The daemon ensures
# its own Dolt SQL server is up (ensureDoltServerRunning).
/app/gastown/gt daemon start || echo "WARN: gt daemon start failed at entrypoint — daemon backstop will retry"

exec "$@"
