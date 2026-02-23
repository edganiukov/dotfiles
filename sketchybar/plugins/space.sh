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

# Otherwise redraw: on each display, highlight its own active workspace.
displays | while read -r d uuid; do
  active="$(rift-cli query workspaces --display "$uuid" | jq -r '.[] | select(.is_active) | .index + 1')"
  args=()
  for n in 1 2 3 4 5 6 7 8 9; do
    [ "$n" = "$active" ] && drawing=on || drawing=off
    args+=(--set "space.$d.$n" background.drawing="$drawing")
  done
  sketchybar "${args[@]}"
done
