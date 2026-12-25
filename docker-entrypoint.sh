#!/bin/sh
set -e

# If the first argument is a known subcommand or flag, prepend the binary name.
# This allows: docker run ... login -config /data/config.yaml
# instead of:  docker run ... garmin-openwa-relay login -config /data/config.yaml
case "$1" in
    run|login|logout|plan|plan-login|backup|restore|status|test-whatsapp|healthcheck|init|version|help|-*)
        set -- garmin-openwa-relay "$@"
        ;;
esac

# If running as root (default), fix data directory permissions and drop to
# the unprivileged relay user. This is needed because bind-mounted volumes
# inherit host ownership, which typically doesn't match the relay UID.
if [ "$(id -u)" = "0" ]; then
    # Everything under /data, not only sessions: the config and the plan
    # session too, which an older image's relay user (another ID) may own.
    find /data \( ! -user relay -o ! -group relay \) -exec chown relay:relay {} +
    exec su-exec relay "$@"
fi

# If already running as non-root (e.g. --user flag or Kubernetes securityContext),
# skip chown and exec directly.
exec "$@"
