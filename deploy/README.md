# Деплой и переезд на VPS

Оба бота используют одну схему: GitHub Actions → SSH → `/opt/APP/releases/ID` → ссылка `current` → systemd. Проверки выполняются до деплоя; конфиги и SQLite не входят в релизы. `deploy/activate.sh` одинаковый в обоих репозиториях.

| Назначение | Этот бот |
|---|---|
| Сервис и системный пользователь | `ban-dislike-bot` |
| Каталог | `/opt/ban-dislike-bot` |
| База | `/opt/ban-dislike-bot/data/bot.db` |
| Окружение | `/etc/ban-dislike-bot.env` |
| Логи | `journalctl -u ban-dislike-bot` |

## 1. Подготовка нового сервера

Команды для Ubuntu/Debian. Замените `YOUR_USER` и `YOUR_HOST` своим SSH-пользователем и адресом. Deploy-пользователь владеет релизами; отдельный системный пользователь может писать только в `data/`.

```bash
sudo apt update
sudo apt install -y ca-certificates tzdata openssh-server sqlite3
sudo useradd --system --user-group --home-dir /nonexistent --shell /usr/sbin/nologin ban-dislike-bot
sudo install -d -o YOUR_USER -g YOUR_USER -m 0755 /opt/ban-dislike-bot /opt/ban-dislike-bot/releases
sudo install -d -o ban-dislike-bot -g ban-dislike-bot -m 0700 /opt/ban-dislike-bot/data
```

Если системный пользователь уже существует, пропустите `useradd`. Каждый бот получает свой каталог и своего пользователя. Публичные HTTP-порты и Go на сервере не нужны.

## 2. Конфигурация

С локальной машины:

```bash
scp deploy/ban-dislike-bot.env.example deploy/ban-dislike-bot.service YOUR_USER@YOUR_HOST:/tmp/
```

На новом сервере:

```bash
sudo install -o root -g root -m 0600 /tmp/ban-dislike-bot.env.example /etc/ban-dislike-bot.env
sudo editor /etc/ban-dislike-bot.env
```

Укажите настоящий `TELEGRAM_BOT_TOKEN`; `DB_PATH` оставьте `/opt/ban-dislike-bot/data/bot.db`. Для переноса скопируйте значения старого env, включая параметры антиспама.

## 3. Systemd и доступ для деплоя

На новом сервере:

```bash
sudo install -m 0644 /tmp/ban-dislike-bot.service /etc/systemd/system/ban-dislike-bot.service
sudo systemctl daemon-reload
sudo systemctl enable ban-dislike-bot
command -v systemctl
sudo visudo -f /etc/sudoers.d/ban-dislike-bot-deploy
```

Добавьте, заменив пользователя и путь к `systemctl` при необходимости:

```text
YOUR_USER ALL=(root) NOPASSWD: /usr/bin/systemctl restart ban-dislike-bot
```

Первый запуск произойдёт при деплое. Сервис пока не запускайте, если старый бот работает с тем же токеном.

## 4. GitHub Actions

В каждом репозитории создайте Environment `production` с secrets:

- `VPS_HOST` — адрес нового сервера;
- `VPS_USER` — deploy-пользователь;
- `VPS_SSH_KEY` — его закрытый SSH-ключ;
- `VPS_HOST_KEY` — проверенная полная строка `known_hosts`, например `203.0.113.10 ssh-ed25519 AAAA...`.

Открытый ключ деплоя добавьте в `~/.ssh/authorized_keys` пользователя `YOUR_USER` на новом сервере. Host key и fingerprint получите через доверенную консоль сервера:

```bash
sudo cat /etc/ssh/ssh_host_ed25519_key.pub
sudo ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
uname -m
```

Хост в `VPS_HOST_KEY` должен совпадать с `VPS_HOST`. Не заменяйте проверку ключа слепым `ssh-keyscan`.

Создайте **repository variable** `VPS_GOARCH`: `amd64` для `x86_64` или `arm64` для `aarch64`, по умолчанию `amd64`. Это именно переменная репозитория: она нужна до выбора runner. ARM использует GitHub runner `ubuntu-24.04-arm`; он должен быть доступен для вашего репозитория. Сборка без CGO: `make build-linux GOARCH=arm64` или `make build-linux`.

## 5. Перенос без потери SQLite

До переключения secrets/запуска нового workflow дождитесь завершения старых деплоев и временно отключите Actions в обоих репозиториях. Следующие действия выполняются отдельно для каждого бота.

1. На старом сервере остановите и отключите сервис, чтобы он не запустился после reboot:

```bash
sudo systemctl disable --now ban-dislike-bot
sudo sqlite3 /opt/ban-dislike-bot/data/bot.db ".backup '/tmp/ban-dislike-bot-transfer.db'"
sudo chmod 600 /tmp/ban-dislike-bot-transfer.db
sudo chown YOUR_USER:YOUR_USER /tmp/ban-dislike-bot-transfer.db
```

Для `ban-dislike-bot` проверьте реальный старый `DB_PATH`; для `sosal-bot` указан путь прежнего деплоя. `.backup` создаёт согласованную SQLite-копию, включая данные из WAL. Не копируйте работающую базу обычным `scp`.

2. Со своей машины скачайте backup со старого сервера и загрузите на новый:

```bash
scp YOUR_USER@OLD_HOST:/tmp/ban-dislike-bot-transfer.db ./ban-dislike-bot-transfer.db
chmod 600 ./ban-dislike-bot-transfer.db
scp ./ban-dislike-bot-transfer.db YOUR_USER@NEW_HOST:/tmp/
```

3. На новом сервере проверьте базу и установите её до первого деплоя:

```bash
sqlite3 /tmp/ban-dislike-bot-transfer.db 'PRAGMA integrity_check;'
sudo install -o ban-dislike-bot -g ban-dislike-bot -m 0600 /tmp/ban-dislike-bot-transfer.db /opt/ban-dislike-bot/data/bot.db
```

Ожидается `ok`; при другом ответе остановитесь и проверьте копию. Не перезаписывайте базу уже запущенного нового сервиса. Перенесите также реальные настройки из старого конфига. Сохраните backup до проверки работы бота; временные копии содержат пользовательские данные.

4. Обновите secrets на новый сервер, включите Actions и вручную запустите workflow с основной ветки. Push в `main` тоже выполняет деплой. На старом сервере бот должен оставаться остановленным.

```bash
systemctl status ban-dislike-bot --no-pager
journalctl -u ban-dislike-bot --since '10 minutes ago'
readlink /opt/ban-dislike-bot/current
```

Проверьте команды бота и сохранённые данные в Telegram. Проверка systemd подтверждает запуск процесса, но не заменяет эту проверку. При возврате на старый сервер сначала остановите новый бот; после новых записей на новом сервере сначала перенесите актуальную базу обратно.

## 6. Обновления и откат

CI проверяет код, собирает Linux-релиз и загружает его в отдельный каталог. Затем `activate.sh` проверяет checksum всех файлов, атомарно переключает `current`, перезапускает systemd и через 8 секунд проверяет состояние и отсутствие автоматических рестартов. При ошибке возвращает предыдущую ссылку и повторно запускает сервис; workflow завершается ошибкой. При самом первом неудачном деплое предыдущей версии ещё нет.

Схему SQLite приложение обновляет при старте. Перед миграцией для капчи бот сохраняет копию существующей базы рядом с ней в файле `bot.db.pre-captcha.bak`. Откат релиза возвращает код, а восстановление базы выполняется отдельно при необходимости.

Для ручного отката кода выберите проверенный каталог из `releases/` и на сервере выполните от deploy-пользователя:

```bash
cd /opt/ban-dislike-bot
ln -s releases/RELEASE_ID current.rollback
mv -Tf current.rollback current
sudo systemctl restart ban-dislike-bot
```

Старые релизы сохраняются для отката. Удаляйте ненужные каталоги вручную, сохраняя текущий и хотя бы один проверенный предыдущий. Unit и конфигурация устанавливаются администратором отдельно; обычный workflow их не меняет.
