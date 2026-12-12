#!/bin/sh
# Split a version (a tag or `git describe` output) into a package Version and
# Release. Versions may not contain '-', and a build after a tag, or a
# pre-release, must sort below the release it leads to:
#
#   v1.2.3                  -> 1.2.3  1
#   v1.2.3-rc1              -> 1.2.3  0.rc1
#   v1.2.3-5-gabc1234       -> 1.2.3  0.5.gabc1234
#   v1.2.3-5-gabc1234-dirty -> 1.2.3  0.5.gabc1234.dirty
#   abc1234 (no tags)       -> 0.0.0  0.abc1234
set -eu

v="${1:?usage: version.sh VERSION}"
v="${v#v}"
case "${v}" in
*-*)
	tag="${v%%-*}"
	release="0.$(echo "${v#*-}" | tr -- '-' '.')"
	;;
*)
	tag="${v}"
	release="1"
	;;
esac
if ! echo "${tag}" | grep -Eq '^[0-9]+(\.[0-9]+)+$'; then
	release="0.$(echo "${v}" | tr -- '-' '.')"
	tag="0.0.0"
fi
echo "${tag} ${release}"
