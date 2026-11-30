#!/bin/bash
# Полный сброс данных бота на VDS: БД и конспекты.
# .env, бинарники и vosk не трогаем.
set -euo pipefail

APP=${APP:-/opt/ssau-bot}

# ssau-quiz включается вручную: трогаем его только если он был активен до сброса.
quiz_was_active=0
if systemctl is-active --quiet ssau-quiz.service; then
  quiz_was_active=1
fi

echo "stop services"
systemctl stop ssau-tg.service ssau-bbb.service ssau-panel.service ssau-rasp.service 2>/dev/null || true
if [[ "$quiz_was_active" -eq 1 ]]; then
  systemctl stop ssau-quiz.service 2>/dev/null || true
fi

echo "wipe sqlite"
rm -f "$APP/data/"*.db "$APP/data/"*.db-wal "$APP/data/"*.db-shm "$APP/data/"*.db-journal 2>/dev/null || true

echo "wipe recordings / lecture packs"
if [[ -d "$APP/recordings" ]]; then
  find "$APP/recordings" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi

mkdir -p "$APP/data" "$APP/recordings"

echo "start services"
systemctl start ssau-rasp.service ssau-tg.service ssau-panel.service ssau-bbb.service
if [[ "$quiz_was_active" -eq 1 ]]; then
  systemctl start ssau-quiz.service
fi
systemctl is-active ssau-tg ssau-bbb ssau-panel ssau-rasp || true
if [[ "$quiz_was_active" -eq 1 ]]; then
  systemctl is-active ssau-quiz || true
fi

echo "reset done: users/fio/links/lessons/intents/packs/events cleared; заново: «Первый вход» в панели (имя для BBB и подгруппа), пароль — кнопкой в боте"
