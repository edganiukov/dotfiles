#!/bin/sh

. "$CONFIG_DIR/colors.sh"

BATT="$(pmset -g batt)"
PERCENTAGE="$(echo "$BATT" | grep -Eo '[0-9]+%' | cut -d% -f1)"

if [ "$PERCENTAGE" = "" ]; then
  exit 0
fi

# [+] on AC power, [=] on battery, a red [!] when the battery is running low.
if echo "$BATT" | grep -q 'AC Power'; then
  sketchybar --set "$NAME" icon="[+]" icon.color="$DIM" label="${PERCENTAGE}%" label.color="$MID"
elif [ "$PERCENTAGE" -le 20 ]; then
  sketchybar --set "$NAME" icon="[!]" icon.color="$ALERT" label="${PERCENTAGE}%" label.color="$ALERT"
else
  sketchybar --set "$NAME" icon="[=]" icon.color="$DIM" label="${PERCENTAGE}%" label.color="$MID"
fi
