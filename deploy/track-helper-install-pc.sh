#!/bin/sh
# Ставит помощника слежения на PC тем же сценарием, что на ноутбуке. Вызов: graft install-helper-pc.
# Файлы уходят в свою временную папку на PC и убираются вместе с ней.
set -eu
user=$1
bin=$2
here=$(cd "$(dirname "$0")" && pwd)
tar cf - -C "$bin" aguard aguard-track-helper -C "$here" track-helper-install.sh aguard-track-helper.service |
	ssh -o BatchMode=yes -o ConnectTimeout=10 root@pc "set -eu
d=\$(mktemp -d /var/tmp/aguard-helper.XXXXXX)
trap 'rm -rf \"\$d\"' EXIT
tar xf - -C \"\$d\"
chmod 755 \"\$d\"
sh \"\$d/track-helper-install.sh\" '$user' \"\$d\""
