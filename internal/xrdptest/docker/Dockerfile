# An xrdp server for gopher-rdp's tests: xrdp and xorgxrdp on Debian, whose
# test session logs the key and button events it receives and offers xclip.
# A client that sends rdptest's credentials goes straight into the session
# (autorun=Xorg). `just test-xrdp` builds it and runs the tests against it.
FROM debian:trixie-slim@sha256:353279db7fe205451ab3aaf24621c31ce51c344b72fc8a1e9e8003dc03833747

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      xrdp xorgxrdp ssl-cert x11-utils x11-xserver-utils x11-xkb-utils xclip xdotool \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --create-home --shell /bin/sh rdptest \
 && sed -i 's/^autorun=$/autorun=Xorg/' /etc/xrdp/xrdp.ini \
 && grep -q '^autorun=Xorg$' /etc/xrdp/xrdp.ini

COPY entrypoint.sh /usr/local/bin/xrdp-test-entrypoint
COPY startwm.sh /etc/xrdp/startwm.sh

EXPOSE 3389
ENTRYPOINT ["/usr/local/bin/xrdp-test-entrypoint"]
