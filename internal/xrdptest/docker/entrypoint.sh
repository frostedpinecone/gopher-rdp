#!/bin/sh
# Starts the test server: gives the test user, rdptest, the password in
# RDP_PASSWORD, then runs xrdp's session manager and xrdp in the
# foreground.
set -eu
: "${RDP_PASSWORD:?set RDP_PASSWORD to the password of the test user}"
printf 'rdptest:%s\n' "$RDP_PASSWORD" | chpasswd
install -d -o xrdp -g xrdp /run/xrdp
xrdp-sesman --nodaemon &
exec xrdp --nodaemon
