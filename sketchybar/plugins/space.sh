#!/bin/bash

# Workspace tags are named space.<display>.<n>: <display> is sketchybar's
# display number and <n> counts from 1. Rift's workspace index counts from 0.

displays() {
  sketchybar --query displays | jq -r '.[] | "\(.["arrangement-id"]) \(.UUID)"'
}

# As a tag's click_script, `space.sh <display> <rift index>`: switch that
# display to the workspace.
if [ $# -eq 2 ]; then
  uuid="$(displays | awk -v d="$1" '$1 == d { print $2 }')"
  focused="$(rift-cli query displays | jq -r '.[] | select(.is_active_context) | .uuid')"
  # Rift switches workspaces on the focused display. `display focus` also
  # moves the pointer to the middle of that display, so only use it for a
  # tag on a display that does not have focus yet.
  [ "$uuid" = "$focused" ] || rift-cli execute display focus --uuid "$uuid"
  rift-cli execute workspace switch "$2"
  exit
fi

# Otherwise redraw each display's tags and layout indicator from its own
# workspaces.
source "$CONFIG_DIR/colors.sh"

displays | while read -r d uuid; do
  args=()
  while read -r n active count mode; do
    if [ "$active" = true ]; then
      args+=(--set "space.$d.$n" icon.color="$FG" background.drawing=on)
      case "$mode" in
        bsp) layout="[]=" ;;
        stack) layout="[$count]" ;;
        *) layout="$mode" ;;
      esac
      args+=(--set "layout.$d" label="$layout")
    elif [ "$count" -gt 0 ]; then
      args+=(--set "space.$d.$n" icon.color="$MID" background.drawing=off)
    else
      args+=(--set "space.$d.$n" icon.color="$DIM" background.drawing=off)
    fi
  done < <(rift-cli query workspaces --display "$uuid" |
           jq -r '.[] | "\(.index + 1) \(.is_active) \(.window_count) \(.layout_mode)"')
  sketchybar "${args[@]}"
done
