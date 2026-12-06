#!/bin/sh

. "$CONFIG_DIR/colors.sh"

# Asked from the system rather than read from the volume_change event, so the
# value is also there right after the bar starts, and mute is known.
set -- $(osascript -e 'tell (get volume settings) to return (output volume as text) & " " & (output muted as text)')

# <) is a speaker; muted is a red <x with no value.
if [ "$2" = true ]; then
  sketchybar --set "$NAME" icon="<x" icon.color="$ALERT" label.drawing=off
else
  sketchybar --set "$NAME" icon="<)" icon.color="$DIM" label="$1%" label.drawing=on
fi
