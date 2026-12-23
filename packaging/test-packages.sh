#!/bin/bash
# Install each package in dist/ for the Docker host's architecture on the
# system it is for, and check what it installed:
#   EL9 RPM on almalinux:9, EL10 RPM on almalinux:10, deb on debian:12.
#
#   packaging/test-packages.sh [DIST_DIR]
set -euo pipefail

dist=$(cd "${1:-dist}" && pwd)
case "$(docker version -f '{{.Server.Arch}}')" in
amd64) rpmarch=x86_64 debarch=amd64 ;;
arm64) rpmarch=aarch64 debarch=arm64 ;;
*) echo "unsupported Docker architecture" >&2; exit 1 ;;
esac

# shellcheck disable=SC2016 # expands in the container
check='set -e
id htcondor-iri
htcondor-iri version
test -x /usr/sbin/htcondor-iri
test "$(stat -c %U:%a /var/lib/htcondor-iri)" = htcondor-iri:700
test "$(stat -c %U:%a /etc/htcondor-iri/passwords.d)" = htcondor-iri:700
test "$(stat -c %U:%a /etc/htcondor-iri/tokens.d)" = htcondor-iri:700
for f in /etc/condor/config.d/60-htcondor-iri.conf /etc/condor-ce/config.d/60-htcondor-iri.conf \
	/etc/condor-ce/config.d/61-htcondor-iri-idtokens.conf /etc/condor-ce/config.d/62-htcondor-iri-offhost.conf \
	/etc/htcondor-iri/condor_config \
	/usr/lib/systemd/system/htcondor-iri.service /usr/share/doc/htcondor-iri/examples/ap-colocated.conf; do
	test -s "$f"
done
# Disabled until the admin enables them.
! grep -q "^DAEMON_LIST" /etc/condor/config.d/60-htcondor-iri.conf /etc/condor-ce/config.d/60-htcondor-iri.conf
! grep -q "^[^#]" /etc/condor-ce/config.d/61-htcondor-iri-idtokens.conf /etc/condor-ce/config.d/62-htcondor-iri-offhost.conf'

run() { # image package install-command
	local image=$1 pkg=$2 install=$3 n
	n=$(find "$dist" -maxdepth 1 -name "$pkg" | wc -l)
	[ "$n" -eq 1 ] || { echo "want one $pkg in $dist, found $n" >&2; return 1; }
	echo "== $pkg on $image"
	docker run --rm -v "$dist:/dist:ro" "$image" bash -c "$install /dist/$pkg && $check"
}

run almalinux:9 "htcondor-iri-*.el9.$rpmarch.rpm" 'rpm -i'
run almalinux:10 "htcondor-iri-*.el10.$rpmarch.rpm" 'rpm -i'
run debian:12 "htcondor-iri_*_$debarch.deb" 'dpkg -i'
echo "packages ok"
