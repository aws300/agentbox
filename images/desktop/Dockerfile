# syntax=docker/dockerfile:1
#
# agentbox desktop environment for Amazon Bedrock AgentCore Runtime v2: the
# agentbox base image (../base) plus a graphical desktop built the way E2B
# Desktop is built (see README.md): Xvfb, an Xfce session, x11vnc and E2B's
# noVNC fork, driven with xdotool and scrot through the `sanddesk` command.
# boxd stays the daemon. Nothing of the desktop runs until `sanddesk start`.
#
#   docker buildx build --platform linux/arm64 --build-arg BASE_IMAGE=agentbox-base -t agentbox-desktop .

ARG BASE_IMAGE=agentbox-base
ARG DEBIAN_VERSION=trixie-slim

# Fetches noVNC and websockify at pinned commits, laid out as in E2B's
# template: /opt/noVNC, websockify in utils/websockify, index.html -> vnc.html.
FROM --platform=$BUILDPLATFORM debian:${DEBIAN_VERSION} AS novnc
# E2B's fork of noVNC 1.7.0, branch e2b-desktop: no control bar, no logo.
ARG NOVNC_REPO=https://github.com/e2b-dev/noVNC.git
ARG NOVNC_COMMIT=af7c2d17a92b04025a0b91c21b45dcbf7d3ff5e8
# websockify v0.12.0, the version E2B's template clones.
ARG WEBSOCKIFY_REPO=https://github.com/novnc/websockify.git
ARG WEBSOCKIFY_COMMIT=99f83ca08390dc876b1b3580c210abea5b9f4edd
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates git; \
    fetch() { \
      git init -q "$3"; \
      git -C "$3" fetch -q --depth 1 "$1" "$2"; \
      git -C "$3" checkout -q FETCH_HEAD; \
      [ "$(git -C "$3" rev-parse HEAD)" = "$2" ]; \
      rm -rf "$3/.git"; \
    }; \
    fetch "${NOVNC_REPO}" "${NOVNC_COMMIT}" /opt/noVNC; \
    fetch "${WEBSOCKIFY_REPO}" "${WEBSOCKIFY_COMMIT}" /opt/noVNC/utils/websockify; \
    cd /opt/noVNC; \
    # Not needed to serve the client: tests, translation sources, packaging,
    # developer tooling, and of docs everything but the licence texts.
    rm -rf .github tests po snap eslint.config.mjs karma.conf.cjs AI_POLICY.md \
           utils/b64-to-binary.pl utils/genkeysymdef.js utils/u2x11 utils/validate; \
    find docs -mindepth 1 ! -name 'LICENSE.*' -delete; \
    cd utils/websockify; \
    rm -rf .github tests docs docker Windows rebind rebind.c Makefile MANIFEST.in setup.py \
           test-requirements.txt tox.ini; \
    cd /opt/noVNC; \
    # The page does not carry E2B's name and icons: they are E2B's marks, not
    # part of what the licences grant.
    sed -i -e 's|<title>E2B VNC</title>|<title>Desktop</title>|' -e '\|icons/e2b/|d' vnc.html; \
    rm -rf app/images/icons/e2b; \
    ! grep -qi 'e2b' vnc.html; \
    ln -s vnc.html index.html; \
    printf '%s\n' \
      "noVNC: ${NOVNC_REPO} at ${NOVNC_COMMIT} (branch e2b-desktop, E2B's fork of noVNC 1.7.0)." \
      "websockify: ${WEBSOCKIFY_REPO} at ${WEBSOCKIFY_COMMIT} (v0.12.0), in utils/websockify." \
      "Changed here: vnc.html has the title \"Desktop\" and no links to E2B's icons;" \
      "app/images/icons/e2b is removed; tests, translation sources (po), packaging and developer" \
      "files are removed; index.html is a link to vnc.html; noVNC's launcher utils/novnc_proxy is" \
      "utils/novnc_proxy.real, unchanged, and utils/novnc_proxy starts it, on the served port as" \
      "well. Nothing else differs from the commits." \
      "Licences: LICENSE.txt and docs/LICENSE.* (noVNC), utils/websockify/COPYING (websockify)." \
      > SOURCE; \
    test -x utils/novnc_proxy; test -x utils/websockify/run; test -f LICENSE.txt; \
    test -f utils/websockify/COPYING

FROM ${BASE_IMAGE}
USER root
# The system font for Chinese, Japanese and Korean text. fonts-noto-cjk is
# the fuller choice (about 60 MB more, compressed).
ARG CJK_FONT_PACKAGE=fonts-wqy-microhei
# WITH_BROWSER=false leaves Firefox out (about 80 MB less, compressed).
ARG WITH_BROWSER=true
# E2B Desktop's stack (template/template.py of github.com/e2b-dev/desktop),
# from Debian:
#   Xvfb and the X tools the SDK calls (xdpyinfo, xrandr, xset), xauth
#   the Xfce session: session manager, window manager, desktop, panel,
#     settings daemon; D-Bus for it
#   x11vnc, xdotool, scrot, gtk-launch (libgtk-3-bin), xdg-open (xdg-utils)
#   programs to work with: a terminal (xfce4-terminal), a text editor
#     (mousepad; E2B has gedit), a file manager (thunar; E2B has pcmanfm) and
#     Firefox ESR
#   python3 for websockify and for `sanddesk`; netstat (net-tools), which
#     the SDK uses to wait for the stream's port
# Left out of E2B's list, because the examples do not need them:
# xfce4-goodies, LibreOffice, Chrome, VS Code, xpaint, xpdf, galculator,
# tint2, x11-apps, xserver-xorg, ffmpeg, numpy, netcat, sudo.
# Licence files of the packages installed here stay in /usr/share/doc.
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
      python3 \
      xvfb x11-utils x11-xserver-utils xauth \
      dbus-x11 xfce4-session xfwm4 xfdesktop4 xfce4-panel xfce4-settings xfconf \
      tango-icon-theme fonts-dejavu-core "${CJK_FONT_PACKAGE}" \
      xfce4-terminal mousepad thunar \
      x11vnc xdotool scrot libgtk-3-bin xdg-utils net-tools; \
    if [ "${WITH_BROWSER}" = "true" ]; then \
      apt-get install -y --no-install-recommends firefox-esr; \
    fi; \
    rm -rf /var/lib/apt/lists/* /usr/share/man/* /usr/share/locale/*; \
    find /usr/share/doc -type f ! -name copyright -delete; \
    find /usr/share/doc -depth -type d -empty -delete; \
    fc-cache -f; \
    command -v Xvfb startxfce4 x11vnc xdotool scrot gtk-launch xdg-open xdpyinfo xrandr >/dev/null

COPY --from=novnc /opt/noVNC /opt/noVNC
COPY files/xfce4-desktop.xml files/xfwm4.xml /etc/xdg/xfce4/xfconf/xfce-perchannel-xml/
COPY files/noblank.desktop /etc/xdg/autostart/sanddesk-noblank.desktop
COPY files/firefox-policies.json /usr/share/sanddesk/firefox-policies.json
COPY licenses/ /usr/local/share/sanddesk/licenses/
COPY --chmod=0755 sanddesk sanddesk-warmup /usr/local/bin/
# For E2B's Desktop SDK (README.md, "With the E2B Desktop SDK"): before a
# `xdotool type` the text's characters get keys of their own, and noVNC's
# launcher also listens on the served port.
COPY --chmod=0755 shims/xdotool /usr/local/bin/
RUN mv /opt/noVNC/utils/novnc_proxy /opt/noVNC/utils/novnc_proxy.real
COPY --chmod=0755 shims/novnc_proxy /opt/noVNC/utils/novnc_proxy
RUN set -eu; \
    if [ -d /usr/lib/firefox-esr ]; then \
      mkdir -p /usr/lib/firefox-esr/distribution; \
      ln -s /usr/share/sanddesk/firefox-policies.json /usr/lib/firefox-esr/distribution/policies.json; \
    fi; \
    # The session starts no SSH or GnuPG agent: nothing here uses one, and
    # they would outlive the desktop.
    session=/etc/xdg/xfce4/xfconf/xfce-perchannel-xml/xfce4-session.xml; \
    off='<property name="enabled" type="bool" value="false"/>'; \
    sed -i "/<channel name=\"xfce4-session\"/a\\  <property name=\"startup\" type=\"empty\"><property name=\"ssh-agent\" type=\"empty\">${off}</property><property name=\"gpg-agent\" type=\"empty\">${off}</property></property>" "${session}"; \
    grep -q 'name="ssh-agent"' "${session}"; \
    python3 -m compileall -q /opt/noVNC/utils/websockify/websockify; \
    sanddesk --help >/dev/null

# A session of Runtime platform version V2 restores a snapshot, and files of
# the snapshot are slow the first time they are read. boxd runs this command
# in the runtime's build warmup hook (POST /warmup), which makes the files the
# desktop reads fast for new sessions. Create the runtime with that hook
# (README.md).
ENV BOXD_WARMUP_COMMAND="sanddesk-warmup"

# A UTF-8 locale for every command: without one `xdotool type` refuses text
# that is not ASCII (E2B's SDK runs it directly; `sanddesk write` sets its own).
ENV LANG=C.UTF-8

# The box's file API may read a regular file under /tmp, and remove one,
# besides the workspace (../base/README.md, "Extra file roots"): E2B's SDK
# takes a screenshot into /tmp, reads it and removes it. sanddesk keeps its
# records and the stream's key in ~/.sanddesk for that reason.
ENV BOXD_EXTRA_FILE_ROOTS=/tmp

# DISPLAY is not set, so commands stay headless unless they ask for the
# desktop: a program that wants it is started with DISPLAY=:0 (README.md).
#
# The image starts as root for boxd-init alone (../base/README.md, "A mounted
# workspace"); boxd and everything of the desktop run as the user box.
USER root
