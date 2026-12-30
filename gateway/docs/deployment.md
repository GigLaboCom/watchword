# Развёртывание и проброс

Шлюз подставляет креды в любой запрос, который до него дошёл. Поэтому главное
при развёртывании — кто может достучаться до его порта. Второй вопрос — какой
адрес шлюза видит клиент:

- MCP-соединение открывает сам процесс Claude Code;
- файловые ссылки `/f/<id>` открывает `curl` из Bash модели, а Bash работает в
  песочнице.

Это два разных сетевых контекста.

| Вариант | Адрес MCP для Claude Code | `listen` | `public_base_url` | Готовый конфиг |
|---|---|---|---|---|
| [A. Хост](#a-хост-без-docker) | `http://127.0.0.1:3001/mcp/watchword` | `127.0.0.1:3001` | `http://127.0.0.1:3001` | [`host.yaml`](../examples/host.yaml) |
| [B. Docker на той же машине](#b-docker-на-той-же-машине) | `http://127.0.0.1:3001/mcp/watchword` | `0.0.0.0:3001` в контейнере | `http://127.0.0.1:3001` | [`docker.yaml`](../examples/docker.yaml) |
| [C. devcontainer](#c-claude-code-в-devcontainer) | `http://watchword-gw:3001/mcp/watchword` | `0.0.0.0:3001` в контейнере | `http://watchword-gw:3001` | [`devcontainer.yaml`](../examples/devcontainer.yaml) |
| [D. Удалённый хост, Kubernetes](#d-удалённый-хост-или-kubernetes) | `http://127.0.0.1:3001/mcp/watchword` через туннель | как в B | `http://127.0.0.1:3001` | как в B, плюс `local_token` |
| [E. stdio](#e-stdio-без-демона) | команда `watchword-gateway stdio` | — | случайный порт `127.0.0.1` | [`stdio.yaml`](../examples/stdio.yaml) |

Как выбрать:

- **A** — проще всего, но Bash модели работает под тем же пользователем, что и
  шлюз (см. [security.md](security.md#хост-тот-же-пользователь)).
- **B** — секреты и токены живут в контейнере, а не в вашем домашнем каталоге.
- **C** — Claude Code уже работает в devcontainer.
- **E** — не нужен постоянно запущенный процесс. Каждая сессия Claude Code
  запускает свой шлюз.

`0.0.0.0` — адрес для прослушивания, а не для подключения. В `public_base_url`
его не пишут; шлюз и сам заменяет его на `127.0.0.1`, если `public_base_url` не задан.

## A. Хост, без Docker

```bash
watchword-gateway serve --config ~/.config/watchword-gateway/config.yaml
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
```

На macOS песочница Claude Code по умолчанию не пускает команды к localhost.
Чтобы работали файловые ссылки, нужен `allowLocalBinding` (см.
[claude-code.md](claude-code.md#песочница-bash)).

### Автозапуск на macOS (launchd)

Шаблон — [`../examples/com.watchword.gateway.plist`](../examples/com.watchword.gateway.plist).
Поправьте в нём пути, затем:

```bash
cp gateway/examples/com.watchword.gateway.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.watchword.gateway.plist
launchctl kickstart -k gui/$(id -u)/com.watchword.gateway   # перезапуск после правки конфига
launchctl bootout gui/$(id -u)/com.watchword.gateway        # остановить и выгрузить
tail -f /tmp/watchword-gateway.log
```

У launchd короткий `PATH` (`/usr/bin:/bin:/usr/sbin:/sbin`). Для секретов через
`command` указывайте полный путь (`/opt/homebrew/bin/op`) или добавьте в plist
`EnvironmentVariables` → `PATH`. `security` лежит в `/usr/bin`, его видно и так.

### Автозапуск на Linux (systemd --user)

`~/.config/systemd/user/watchword-gateway.service`:

```ini
[Unit]
Description=watchword-gateway

[Service]
ExecStart=%h/.local/bin/watchword-gateway serve --config %h/.config/watchword-gateway/config.yaml
Restart=on-failure

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now watchword-gateway
journalctl --user -u watchword-gateway -f
```

## B. Docker на той же машине

```bash
docker compose -f gateway/docker-compose.yml up -d --build
docker compose -f gateway/docker-compose.yml logs -f
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
```

[`../docker-compose.yml`](../docker-compose.yml) собирает образ из корня
репозитория, монтирует [`../examples/docker.yaml`](../examples/docker.yaml) как
`/etc/watchword-gateway/config.yaml`, а токены хранит в volume `gw-tokens`
(`/data/tokens`).

То же без compose:

```bash
docker build -f gateway/Dockerfile -t watchword-gateway .
docker run -d --name watchword-gw --restart unless-stopped \
  -p 127.0.0.1:3001:3001 \
  -v "$PWD/gateway/examples/docker.yaml:/etc/watchword-gateway/config.yaml:ro" \
  -v watchword-gw-tokens:/data/tokens \
  watchword-gateway
```

**Публикуйте порт только как `127.0.0.1:3001:3001`.** Запись `3001:3001`
открывает порт на всех интерфейсах хоста. Тогда вашими кредами сможет
пользоваться любой, кто видит машину в сети или VPN. Внутри контейнера шлюз
слушает `0.0.0.0:3001` (так задано в образе через `WATCHWORD_GW_LISTEN`), поэтому
предупреждение о не-loopback адресе в логах контейнера — ожидаемое.

Секреты в контейнере:

- `env:` — переменные из `environment:` в compose или `docker run -e`;
- `file:` — Docker secrets (`/run/secrets/<name>`) или смонтированный файл;
- `command:` — только программы, которые есть в образе. Keychain хоста из
  контейнера недоступен;
- `oauth:` — `token_store` на volume, например `/data/tokens/watchword.json`.

OAuth-логин: откройте в браузере хоста `http://127.0.0.1:3001/oauth/login/watchword`.
`redirect_uri` по умолчанию — `http://127.0.0.1:3001/oauth/callback`, этот адрес
нужно зарегистрировать в IdP.

**Другой порт на хосте.** Например, при `-p 127.0.0.1:4001:3001` поменяйте:

- `public_base_url: http://127.0.0.1:4001`;
- `oauth.redirect_uri: http://127.0.0.1:4001/oauth/callback`;
- адрес в `claude mcp add`.

**stdio-серверы через `npx`/`uvx`** требуют runtime в образе:
`docker build -f gateway/Dockerfile --build-arg RUNTIME_IMAGE=node:22-alpine …`.

## C. Claude Code в devcontainer

Шлюз — отдельный сервис в той же Docker-сети, что и контейнер с Claude Code. В
контейнере `dev` нет ни секретов, ни volume с токенами: он видит только порт шлюза.

1. Соберите образ шлюза из репозитория watchword:
   `docker build -f gateway/Dockerfile -t watchword-gateway .`
2. Скопируйте в `.devcontainer/` своего проекта:
   - [`../examples/devcontainer-compose.yml`](../examples/devcontainer-compose.yml) → `.devcontainer/compose.yml`;
   - [`../examples/devcontainer.yaml`](../examples/devcontainer.yaml) → `.devcontainer/watchword-gateway.yaml`.
3. `.devcontainer/devcontainer.json`:
   ```json
   {
     "name": "project",
     "dockerComposeFile": "compose.yml",
     "service": "dev",
     "workspaceFolder": "/workspaces/project"
   }
   ```
4. Внутри devcontainer:
   ```bash
   claude mcp add --transport http watchword http://watchword-gw:3001/mcp/watchword
   ```
5. Логин, если используется OAuth. Порт наружу не опубликован, поэтому подходит
   device flow; выполните на хосте:
   ```bash
   docker exec -it "$(docker ps -qf name=watchword-gw)" watchword-gateway login --device watchword
   ```
   Или опубликуйте порт на `127.0.0.1` хоста и задайте
   `login_base_url: http://127.0.0.1:3001`: тогда ошибка в `claude mcp list` и
   URL elicitation дадут ссылку, которая открывается в браузере хоста (см.
   [client-login.md](client-login.md#login_base_url)).

Что важно:

- `public_base_url: http://watchword-gw:3001` — имя сервиса в Docker DNS. Это имя
  автоматически попадает в список допустимых `Host`.
- В песочнице Linux у каждой команды свой loopback, поэтому файловые ссылки идут
  через Docker DNS. Имя нужно разрешить в песочнице:
  `{"sandbox": {"network": {"allowedDomains": ["watchword-gw"]}}}`.
- Для браузерного логина можно временно опубликовать порт
  (`ports: ["127.0.0.1:3001:3001"]`) и открыть `http://127.0.0.1:3001/oauth/login/watchword`.
- `client_auth: oauth` (логин кнопкой Authenticate в Claude Code) здесь не
  работает: Claude Code отправляет креды на token endpoint только по HTTPS или
  loopback, а `watchword-gw` — ни то, ни другое. Подробнее — в
  [client-login.md](client-login.md#ограничения-claude-code).

## D. Удалённый хост или Kubernetes

Клиент по-прежнему видит localhost, а до шлюза доходит туннель:

```bash
ssh -N -L 127.0.0.1:3001:127.0.0.1:3001 gw-host
kubectl port-forward svc/watchword-gw 3001:3001     # по умолчанию слушает только localhost
```

- `public_base_url: http://127.0.0.1:3001` — адрес на стороне клиента, порт тот же,
  что в туннеле. Туннель передаёт `Host: 127.0.0.1:3001`, а он разрешён всегда.
- Включите [`local_token`](security.md#локальный-токен): на удалённой стороне порт
  может увидеть кто-то ещё (другие поды, пользователи хоста).

Для Kubernetes:

- **Одна реплика.** Сессии, файловые ссылки и блокировка хранилища токенов живут
  в памяти и на локальном диске одного процесса.
- **Без Ingress и LoadBalancer.** Достаточно `Service` типа `ClusterIP` и
  `kubectl port-forward`.
- **Конфиг** — из `ConfigMap`, статические секреты — из `Secret` через `file:`.
- **`token_store` OAuth** — на томе с записью (PVC или `emptyDir` с повторным
  логином после рестарта). Том из `Secret` только для чтения, а шлюз переписывает
  файл при каждой ротации refresh-токена.

## E. stdio, без демона

```bash
claude mcp add watchword -- watchword-gateway stdio --config /abs/path/stdio.yaml
```

Для одного сервера конфиг не нужен, хватит флагов:

```bash
claude mcp add watchword -- watchword-gateway stdio \
  --url https://watchword.example.com/mcp --token-file ~/.config/watchword-gateway/token
```

Вместо `--token-file` можно указать `--token-env`, `--token-command` или
`--oauth` (все флаги — в [reference.md](reference.md#один-сервер-без-конфига)).
Разница с конфигом: адрес Watchword виден в настройках Claude Code и в
`claude mcp list`. Если он не должен там появляться, передайте его переменной
окружения (`--url-env WATCHWORD_URL`) или берите `--config`.

- Claude Code запускает шлюз дочерним процессом, по одному на сессию. Каждый
  процесс открывает свою сессию к upstream.
- Если в конфиге несколько серверов, нужен `--server NAME`, иначе берётся `default_server`.
- Файловые ссылки обслуживает HTTP-листенер на случайном порту `127.0.0.1` в том
  же процессе (`stdio.files_listen`). На macOS для них нужен `allowLocalBinding`.
- OAuth: один раз выполните `watchword-gateway login watchword` в терминале.
  Процессы делят `token_store` через файловую блокировку (см.
  [oauth.md](oauth.md#несколько-процессов)).
- Лог шлюза идёт в stderr. Claude Code не показывает его в разговоре; смотрите
  `claude --debug`.

### Старт без связи с сервером

Stdio-сервер, который не ответил на `initialize`, Claude Code помечает как
упавший и сам больше не запускает: до ручного Reconnect в `/mcp` инструментов в
сессии нет. Поэтому шлюз запоминает последние ответы HTTP-сервера на
`initialize` и запросы списков. Если при старте сервер недоступен, шлюз отвечает
из запомненного, и статус остаётся `✔ Connected`.

- **Подключение** происходит при первом вызове инструмента. Пока сервера нет,
  вызов возвращает ошибку `… Nothing was sent to the server; try again later`.
  Сам шлюз такой вызов не повторяет.
- **После подключения** шлюз шлёт `notifications/tools/list_changed`, и клиент
  перечитывает список инструментов.
- **Что считается «недоступен»:** ошибка сети, нет ответа за
  `stdio.connect_timeout`, HTTP 429 и 5xx, истёкший OAuth-логин. Неверный токен
  или адрес (HTTP 401, 403, 404) и нечитаемый секрет — ошибка настройки: её шлюз
  по-прежнему показывает сразу, при подключении.
- **Самый первый запуск** требует связи: запоминать ещё нечего.
- **Что хранится:** описания инструментов и сведения о сервере. Результатов
  вызовов и секретов там нет. Файлы лежат в `stdio.cache_dir` с правами `0600`.
- **Выключить:** `stdio: {offline_start: false}`.

Это работает только в режиме `stdio` и только для серверов с `url`.

### Claude Code в контейнере

Процесс `stdio` заменяет `host.docker.internal`: он работает в том же контейнере,
что и Claude Code, и сам идёт на адрес Watchword. Положите в образ бинарник под
Linux и подключите его:

```bash
CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w' \
  -o watchword-gateway ./gateway/cmd/watchword-gateway     # GOARCH — как у образа
# внутри контейнера:
claude mcp add watchword -- watchword-gateway stdio \
  --url https://watchword.example.com/mcp --token-file /run/secrets/watchword_token
```

Токен и адрес при этом лежат в контейнере, и Bash модели может их прочитать, даже
если адрес передан через `--url-env` или конфиг. Если это
не подходит, берите [вариант C](#c-claude-code-в-devcontainer): там токены только у
контейнера шлюза.

Чтобы запомненные ответы пережили пересоздание контейнера, вынесите
`stdio.cache_dir` на volume.
