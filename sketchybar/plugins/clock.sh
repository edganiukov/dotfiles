#!/bin/sh

# The date is the caption, the time is the value.
sketchybar --set "$NAME" icon="$(date '+%a %-d %b')" label="$(date '+%H:%M')"
