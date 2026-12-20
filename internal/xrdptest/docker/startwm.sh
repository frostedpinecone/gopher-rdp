#!/bin/sh
# The test session, which xrdp-sesman starts for rdptest: a red desktop
# with a 400x300 window at its top left that has the keyboard focus and
# logs the key and button events it receives to /tmp/xev.log. Once the
# window is up, /tmp/session.env names the session's display for
# `docker exec`.
xsetroot -solid '#ff0000'
stdbuf -oL xev -geometry 400x300+0+0 -event keyboard -event button >> /tmp/xev.log 2>&1 &
xev=$!
until window=$(xdotool search --name '^Event Tester$' 2>/dev/null); do
	sleep 0.1
done
xdotool windowfocus "$window"
printf 'DISPLAY=%s\nXAUTHORITY=%s\n' "$DISPLAY" "${XAUTHORITY:-$HOME/.Xauthority}" > /tmp/session.env.new
mv /tmp/session.env.new /tmp/session.env
wait "$xev"
