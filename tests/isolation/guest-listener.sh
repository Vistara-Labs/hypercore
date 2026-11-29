#!/bin/sh
set -eu

if [ "$#" -eq 1 ]; then
    export M0_HTTP_MARKER="$1"
    busybox nc -lk -p 18081 -e "$0" </dev/null >/dev/null 2>&1 &
    listener=$!
    for attempt in 1 2 3 4; do
        if [ "$(busybox wget -Y off -T 1 -qO - http://127.0.0.1:18081/)" = "$M0_HTTP_MARKER" ]; then
            exit 0
        fi
        kill -0 "$listener" || exit 1
        sleep 1
    done
    kill "$listener"
    exit 1
fi

# nc connects this process to a single client. Consume the request headers
# before replying so a socket close cannot discard the response as unread data.
cr=$(printf '\r')
while IFS= read -r header; do
    [ "$header" != "$cr" ] || break
done
printf 'HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s\n' \
    "$((${#M0_HTTP_MARKER} + 1))" "$M0_HTTP_MARKER"
