#!/bin/bash
# Container entrypoint: per-role setup, then supervisord.
#   IRI_ROLE=ce-condor   CE + local HTCondor pool
#   IRI_ROLE=ce-slurm    CE + slurmctld + slurmdbd + MariaDB
#   IRI_ROLE=slurm-node  slurmd
set -euo pipefail

avail=/etc/supervisord.d/available
enable() { for p in "$@"; do ln -sf "$avail/$p.ini" "/etc/supervisord.d/$p.ini"; done; }

case "${IRI_ROLE:?IRI_ROLE is not set}" in
  ce-condor)
    /usr/local/sbin/iri-gen-certs.sh
    enable condor condor-ce
    ;;
  ce-slurm)
    /usr/local/sbin/iri-gen-certs.sh
    # Keep every generated batch script (blah_debug_save_submit_info). The
    # directory is on the shared /home because the Slurm job writes its
    # wrapper stdout/stderr there.
    install -d -m 1777 /home/blahp-debug
    sed -i '/^blah_debug_save_submit_info=/d' /etc/blah.config
    echo 'blah_debug_save_submit_info=/home/blahp-debug' >> /etc/blah.config
    [ -d /var/lib/mysql/mysql ] || /usr/libexec/mariadb-prepare-db-dir mariadb
    install -m 600 /etc/iri/slurmdbd.conf /etc/slurm/slurmdbd.conf
    # A router-defaults file under test replaces the packaged one, keeping the
    # packaged version string.
    alt=/etc/iri/router-defaults/01-ce-router-defaults.conf
    pkg=/usr/share/condor-ce/config.d/01-ce-router-defaults.conf
    if grep -q '^JOB_ROUTER_' "$alt" 2>/dev/null; then
      ver=$(sed -n 's/^HTCondorCEVersion = "\(.*\)"$/\1/p' "$pkg")
      sed "s/@HTCONDORCE_VERSION@/$ver/g" "$alt" > "$pkg"
      echo "router defaults: $alt (sha256 $(sha256sum < "$alt" | cut -c1-12))"
    fi
    enable munge mariadb slurmdbd slurmctld slurm-accounts condor-ce
    ;;
  slurm-node)
    # cgroup v2 nesting (as docker-in-docker does): move every process into a
    # leaf so slurmd can enable controllers and create its own scopes.
    if [ -w /sys/fs/cgroup/cgroup.subtree_control ]; then
      mkdir -p /sys/fs/cgroup/init /sys/fs/cgroup/system.slice
      xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs || true
      sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
    fi
    enable munge slurmd
    ;;
  *)
    echo "unknown IRI_ROLE=$IRI_ROLE" >&2; exit 1 ;;
esac

exec /usr/bin/supervisord -c /etc/supervisord.conf
