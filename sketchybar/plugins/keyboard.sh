#!/bin/bash

. "$CONFIG_DIR/colors.sh"

# this is jank and ugly, I know
LAYOUT="$(defaults read ~/Library/Preferences/com.apple.HIToolbox.plist AppleSelectedInputSources | grep "KeyboardLayout Name" | cut -c 33- | rev | cut -c 2- | rev)"

# specify short layouts individually.
case "$LAYOUT" in
    "\"U.S.\"") SHORT_LAYOUT="US";;
    "Russian") SHORT_LAYOUT="RU";;
    *) SHORT_LAYOUT="N/A";;
esac

# Anything but the usual layout is bright, so it is noticed before typing.
if [ "$SHORT_LAYOUT" = US ]; then
  sketchybar --set keyboard label="$SHORT_LAYOUT" label.color="$MID"
else
  sketchybar --set keyboard label="$SHORT_LAYOUT" label.color="$FG"
fi
