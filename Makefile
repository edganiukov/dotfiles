.PHONY: etc dwl kanshi swayimg user-dirs email mutt weechat tmux

CWD=$(shell pwd)

etc:
	sudo install -Dm644 $(CWD)/etc/polkit-1/rules.d/50-fprintd.rules /etc/polkit-1/rules.d/50-fprintd.rules
	sudo install -Dm644 $(CWD)/etc/pam.d/* /etc/pam.d/
	sudo install -Dm644 $(CWD)/etc/tlp.d/10-battery.conf /etc/tlp.d/10-battery.conf
	sudo install -Dm644 $(CWD)/etc/systemd/logind.conf.d/10-lid.conf /etc/systemd/logind.conf.d/10-lid.conf
	sudo install -Dm644 $(CWD)/etc/systemd/sleep.conf.d/10-suspend-then-hibernate.conf /etc/systemd/sleep.conf.d/10-suspend-then-hibernate.conf
	sudo install -Dm644 $(CWD)/etc/udev/rules.d/70-studio-display.rules /etc/udev/rules.d/70-studio-display.rules
	# Turns off Firefox's Nova redesign; the macos target does the same with defaults.
	sudo install -Dm644 $(CWD)/etc/firefox/policies/policies.json /etc/firefox/policies/policies.json

bin:
	mkdir -p $(HOME)/.local/bin
	ln -sf $(CWD)/bin/ccs $(HOME)/.local/bin/ccs

nvim:
	mkdir -p ~/.config/nvim
	ln -sf $(CWD)/nvim/init.lua $(HOME)/.config/nvim/init.lua
	ln -sfn $(CWD)/nvim/colors $(HOME)/.config/nvim/colors

vim:
	mkdir -p $(HOME)/.vim
	ln -sf $(CWD)/vim/vimrc $(HOME)/.vimrc
	ln -sf $(CWD)/vim/colors $(HOME)/.vim/colors
	curl -sfLo $(HOME)/.vim/autoload/plug.vim --create-dirs \
		https://raw.githubusercontent.com/junegunn/vim-plug/master/plug.vim

tmux:
	ln -sf $(CWD)/tmux.conf $(HOME)/.tmux.conf
	ln -sfn $(CWD)/tmux $(HOME)/.tmux

alacritty:
	mkdir -p $(HOME)/.config/alacritty
	ln -sf $(CWD)/alacritty.toml $(HOME)/.config/alacritty/alacritty.toml

foot:
	mkdir -p $(HOME)/.config/foot
	ln -sf $(CWD)/foot/foot.ini $(HOME)/.config/foot/foot.ini

swayimg:
	mkdir -p $(HOME)/.config/swayimg
	ln -sf $(CWD)/swayimg/init.lua $(HOME)/.config/swayimg/init.lua

git:
	ln -sf $(CWD)/gitconfig $(HOME)/.gitconfig
	ln -sf $(CWD)/tigrc $(HOME)/.tigrc
	ln -sf $(CWD)/jj.toml $(HOME)/.config/jj/config.toml

shell:
	ln -sf $(CWD)/dir_colors $(HOME)/.dir_colors
	ln -sf $(CWD)/bash/bashrc $(HOME)/.bashrc
	ln -sf $(CWD)/bash/bash_profile $(HOME)/.bash_profile
	ln -sf $(CWD)/urlview $(HOME)/.urlview
	ln -sf $(CWD)/ripgreprc $(HOME)/.ripgreprc

user-dirs:
	mkdir -p $(HOME)/.config
	ln -sf $(CWD)/user-dirs.dirs $(HOME)/.config/user-dirs.dirs

dwl:
	mkdir -p $(HOME)/.config/dwl
	ln -sf $(CWD)/dwl/autostart $(HOME)/.config/dwl/autostart
	ln -sf $(CWD)/dwl/restore-outputs $(HOME)/.config/dwl/restore-outputs
	ln -sf $(CWD)/dwl/status $(HOME)/.config/dwl/status

kanshi:
	mkdir -p $(HOME)/.config/kanshi
	ln -sf $(CWD)/kanshi.config $(HOME)/.config/kanshi/config

fonts:
	mkdir -p $(HOME)/.config/fontconfig
	ln -sf $(CWD)/fonts.conf $(HOME)/.config/fontconfig/fonts.conf

dunst:
	mkdir -p $(HOME)/.config/dunst
	ln -sf $(CWD)/dunstrc $(HOME)/.config/dunst/dunstrc

agents:
	# ln -sf $(CWD)/claude-settings.json $(HOME)/.claude/settings.json
	mkdir -p $(HOME)/.pi/agent
	ln -sf $(CWD)/pi/settings.json $(HOME)/.pi/agent/settings.json
	ln -sf $(CWD)/pi/models.json $(HOME)/.pi/agent/models.json 
	ln -sf $(CWD)/pi/extensions $(HOME)/.pi/agent/extensions
	ln -sf $(CWD)/pi/skills $(HOME)/.pi/agent/skills

mutt:
	mkdir -p $(HOME)/.mutt
	ln -sf $(CWD)/mutt/muttrc $(HOME)/.mutt/muttrc
	ln -sf $(CWD)/mutt/conf.d $(HOME)/.mutt/conf.d
	ln -sf $(CWD)/mutt/accounts $(HOME)/.mutt/accounts

email:
	ln -sf $(CWD)/email/mbsyncrc $(HOME)/.mbsyncrc
	install $(CWD)/email/mbsync.service $(HOME)/.config/systemd/user/mbsync.service
	install $(CWD)/email/mbsync.timer $(HOME)/.config/systemd/user/mbsync.timer
	mkdir -p ~/.config/mirador
	ln -sf $(CWD)/email/mirador.toml ~/.config/mirador/config.toml
	install $(CWD)/email/mirador.service $(HOME)/.config/systemd/user/mirador.service

mpv:
	mkdir -p $(HOME)/.config/mpv
	ln -sf $(CWD)/mpv.conf $(HOME)/.config/mpv/mpv.conf
	ln -sf $(CWD)/mpv-input.conf $(HOME)/.config/mpv/input.conf

rtorrent:
	mkdir -p $(HOME)/.rtorrent
	ln -sf $(CWD)/rtorrent.rc $(HOME)/.rtorrent.rc

ncspot:
	mkdir -p $(HOME)/.config/ncspot
	ln -sf $(CWD)/ncspot.toml $(HOME)/.config/ncspot/config.toml

weechat:
	mkdir -p $(HOME)/.weechat/python/autoload $(HOME)/.weechat/themes
	ln -sf $(CWD)/weechat/*.conf $(HOME)/.weechat/
	ln -sf $(CWD)/weechat/weemoji.json $(HOME)/.weechat/weemoji.json
	ln -sf $(CWD)/weechat/python/*.py $(HOME)/.weechat/python/
	ln -sf ../autosort.py $(HOME)/.weechat/python/autoload/autosort.py
	ln -sf ../buffer_autoset.py $(HOME)/.weechat/python/autoload/buffer_autoset.py
	ln -sf ../edit.py $(HOME)/.weechat/python/autoload/edit.py
	ln -sf ../notify_send.py $(HOME)/.weechat/python/autoload/notify_send.py
	ln -sf ../slack.py $(HOME)/.weechat/python/autoload/slack.py
	ln -sf ../theme.py $(HOME)/.weechat/python/autoload/theme.py
	ln -sf $(CWD)/weechat/themes/gnkv.theme $(HOME)/.weechat/themes/gnkv.theme

zathura:
	mkdir $(HOME)/.config/zathura
	ln -sf $(CWD)/zathurarc $(HOME)/.config/zathura/zathurarc

macos:
	mkdir -p $(HOME)/.config/rift
	ln -sf $(CWD)/rift.toml $(HOME)/.config/rift/config.toml
	ln -sf $(CWD)/skhdrc $(HOME)/.skhdrc
	ln -sfn $(CWD)/sketchybar $(HOME)/.config/sketchybar
	mkdir -p $(HOME)/.config/tinycast
	ln -sf $(CWD)/tinycast.json $(HOME)/.config/tinycast/settings.json
	defaults write com.abueammar.tinycast settingsFileEnabled -bool true
	# Tinycast takes cmd+r, so turn off Spotlight's shortcut (symbolic hotkey 64) for it.
	defaults write com.apple.symbolichotkeys AppleSymbolicHotKeys -dict-add 64 \
		'<dict><key>enabled</key><false/><key>value</key><dict><key>parameters</key><array><integer>114</integer><integer>15</integer><integer>1048576</integer></array><key>type</key><string>standard</string></dict></dict>'
	/System/Library/PrivateFrameworks/SystemAdministration.framework/Resources/activateSettings -u
	# Firefox 162 locks the Nova prefs on, so only a policy can turn the redesign off.
	defaults write org.mozilla.firefox EnterprisePoliciesEnabled -bool true
	defaults write org.mozilla.firefox Preferences__browser.nova.enabled__Value -bool false
	defaults write org.mozilla.firefox Preferences__browser.nova.enabled__Status -string locked
	defaults write org.mozilla.firefox Preferences__browser.newtabpage.activity-stream.nova.enabled__Value -bool false
	defaults write org.mozilla.firefox Preferences__browser.newtabpage.activity-stream.nova.enabled__Status -string locked

sqli:
	ln -sf $(CWD)/sqli $(HOME)/.config/sqli

