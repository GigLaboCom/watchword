# Диагностика

## С чего начать

1. `watchword-gateway check --config …` — получает каждый секрет и подключается к
   каждому серверу. Почти все проблемы с кредами и сетью видны здесь, без Claude Code.
2. `log: {level: debug}` в конфиге — подробный лог шлюза в stderr.
3. `curl -s http://127.0.0.1:3001/healthz` — шлюз жив, какие серверы обслуживает,
   сколько открыто сессий.

Ниже тексты ошибок приведены так, как их пишет шлюз. Вместо адреса сервера клиент
видит `<upstream host>` или `<upstream url>`; сам адрес есть в логе.

## Ошибки при старте

| Сообщение | Причина и решение |
|---|---|
| `parsing config: yaml: unmarshal errors: … field X not found in type gateway.…` | Опечатка или ключ не на своём уровне. Сверьтесь с [configuration.md](configuration.md). |
| `no config file given (use --config or WATCHWORD_GW_CONFIG, or --url for one server)` | Не указан ни конфиг, ни адрес сервера. |
| `use either --config or --url`, `--token-file needs --url` | `--url` заменяет конфиг, а флаги токена работают только с ним. См. [reference.md](reference.md#один-сервер-без-конфига). |
| `no servers configured` | Пустой раздел `servers`. |
| `server "x": type must be http or stdio (got "")` | У сервера заданы и `url`, и `command` (или ни то, ни другое). Оставьте одно или задайте `type`. |
| `server "x": url "…" must be an absolute http(s) URL` | В `url` нет схемы или хоста. |
| `… references undefined secret "y"` | Шаблон `${secret:y}` есть, а секрета `y` в `secrets` нет. |
| `secret "x": set exactly one of value, env, file, command, oauth` | У секрета ноль или несколько источников. |
| `secret "x": oauth needs server, issuer or token_url` | OAuth не знает, где сервер авторизации. |
| `secret "x": oauth.server "y" must name an http server` | `oauth.server` указывает на stdio-сервер или несуществующее имя. |
| `public_base_url "…" must be an absolute http(s) URL` | Нужно `http://host:port`, без пути в конце. |
| `default_server "x" is not defined` | Опечатка в `default_server`. |
| `listen 127.0.0.1:3001: … address already in use` | Порт занят, часто уже запущенным шлюзом (launchd, Docker). |

## Claude Code не подключается

`claude mcp list` показывает ошибку, или в `/mcp` сервер не активен.

| Симптом | Причина и решение |
|---|---|
| connection refused | Шлюз не запущен или слушает другой порт. Проверьте `/healthz` и строку `watchword-gateway listening` в логе. В Docker проверьте `-p 127.0.0.1:3001:3001`. |
| HTTP 403 `host not allowed (add it to allowed_hosts)` | Claude Code подключается по имени, которого нет в списке, например по hostname машины. Добавьте его в `allowed_hosts` или подключайтесь по `127.0.0.1`. |
| HTTP 403 `origin not allowed` | Клиент прислал `Origin` (браузерный клиент). Добавьте его в `allowed_origins`. |
| HTTP 401 `missing or wrong local token` | Задан `local_token`, а заголовка нет или он неверен. Проверьте `--header` в `claude mcp add` и то, что переменная задана в окружении, из которого запущен `claude`. |
| HTTP 404 `unknown MCP server "…"; use /mcp/<name>` | Опечатка в имени сервера в URL. Если в конфиге несколько серверов и нет `default_server`, путь `/mcp` без имени не работает. |
| Ошибка в ответе на `initialize`: `cannot call upstream "x": …`, `upstream "x" returned HTTP …` | Шлюз доступен, а upstream нет. Запустите `check`: там будет причина (DNS, TLS, прокси, 401, OAuth). |
| HTTP 502 `gateway cannot reach upstream …` | Для stdio-сервера: процесс не запустился или не удалось получить секреты для его `env`. Причина — в тексте ошибки. |
| HTTP 503 | Достигнут `max_sessions`. Посмотрите `sessions` в `/healthz`. Брошенные сессии закрываются через `session_idle_ttl`. |
| stdio: `✔ Connected`, а вызовы возвращают `… Nothing was sent to the server; try again later` | Сервер недоступен, шлюз стартовал из запомненных описаний ([как это работает](deployment.md#старт-без-связи-с-сервером)). Причина — в начале текста ошибки. Перезапускать ничего не нужно: следующий вызов подключится сам. |
| Подключился, но инструменты падают с `login required` или `needs you to log in` | Нет OAuth-логина. См. [OAuth](#oauth) и [Логин из Claude Code](#логин-из-claude-code) ниже. |

## Секреты

| Сообщение | Причина и решение |
|---|---|
| `secret "x": environment variable X is empty` | Переменной нет в окружении **шлюза**. launchd и systemd не читают `~/.zshrc`. Задайте переменную в plist или unit, или перейдите на `command:` или `file:`. |
| `secret "x": command failed: exit status 1: …` | Команда завершилась с ошибкой, её stderr — в сообщении. Частые случаи: истекла сессия `op` (1Password), Keychain спрашивает разрешение. Запустите команду вручную от того же пользователя. |
| `… executable file not found in $PATH` | Короткий `PATH` у launchd или в Docker. Укажите полный путь к программе. |
| `secret "x": command printed nothing` | Команда отработала, но ничего не вывела. |
| `upstream "x" returned HTTP 401: …` | Шлюз уже обновил секрет и повторил запрос, но upstream всё равно отказал. Токен неверен или у него нет прав. Проверьте значение тем же способом, каким его получает шлюз. |

## OAuth

| Сообщение | Причина и решение |
|---|---|
| `` … login required (run `watchword-gateway login x` …) `` или `The MCP server "y" needs you to log in …` | Нет refresh-токена или IdP отклонил его (`invalid_grant`: отозван, истекла сессия). Откройте ссылку из сообщения или выполните `login`. Перезапускать шлюз не нужно. |
| `protected resource metadata not found` | У upstream нет RFC 9728 metadata (в Watchword не настроен `auth.resource_metadata`). Задайте `issuer` вместо `server`. |
| `authorization server metadata for … not found` | Неверный `issuer` или у IdP нестандартные пути discovery. Задайте `token_url` и `authorization_url` явно. |
| `no client_id configured and the server offers no dynamic registration` | IdP не поддерживает регистрацию клиентов. Создайте клиента в IdP и укажите `client_id`. |
| `the device flow needs oauth.client_id` | Для `login --device` нужен явный `client_id`. |
| `no device authorization endpoint (set oauth.device_authorization_url)` | IdP не объявил device flow в discovery: включите его у клиента или задайте адрес явно. |
| `cannot listen on 127.0.0.1:3001 for the OAuth callback (…)` | На этом порту уже работает `serve`. Откройте `http://127.0.0.1:3001/oauth/login/<secret>` в браузере. |
| `unknown or expired login (state mismatch); start the login again` | Шлюз перезапустился между началом логина и redirect, или открыта старая вкладка. Начните заново. |
| Страница IdP: `redirect_uri` не совпадает | Зарегистрируйте в IdP ровно тот `redirect_uri`, что у шлюза (по умолчанию `http://127.0.0.1:<порт listen>/oauth/callback`). `localhost` и `127.0.0.1` — разные адреса. |
| `token endpoint returned HTTP 400: … invalid_target` или `AADSTS901002` | IdP не принимает параметр `resource`. Задайте `issuer` вместо `server` (см. [oauth.md](oauth.md#discovery)). |
| Предупреждение `the authorization server issued no refresh token …` | Добавьте scope `offline_access` или включите refresh-токены у клиента и API, затем залогиньтесь заново. |
| Через несколько часов снова `login required` (Keycloak) | Refresh-токен привязан к SSO-сессии. Нужен `offline_access`. |

## Логин из Claude Code

См. [client-login.md](client-login.md).

| Симптом | Причина и решение |
|---|---|
| `! Needs authentication` в `claude mcp list` | Сервер с `client_auth: oauth`: у Claude Code нет токена шлюза, или токен отозван, или нужен логин upstream. `/mcp` → сервер → Authenticate или `claude mcp login <имя>`. |
| `✘ Failed to connect: The MCP server "x" needs you to log in …` | Нужен логин в upstream. Откройте ссылку из текста, затем `/mcp` → Reconnect. Если ссылка не открывается в браузере (адрес из Docker-сети), задайте `login_base_url`. |
| Claude Code не предлагает Authenticate, сервер просто падает с 401 | В `claude mcp add` передан `--header 'Authorization: …'`: со статическим заголовком Claude Code OAuth не запускает. Удалите и добавьте сервер без заголовка. |
| OAuth Claude Code не стартует при подключении по `http://watchword-gw:3001` | Claude Code шлёт креды на token endpoint только по HTTPS или loopback. В devcontainer используйте `login_prompt` и `login_base_url` вместо `client_auth: oauth`. |
| Страница шлюза `Unknown client_id …` | Ключ `client_oauth.key_file` сменился (удалён, другой путь, другой контейнер). Выполните `claude mcp logout <имя>`, затем снова Authenticate. |
| `invalid_redirect_uri: redirect URI "…" must be http(s) on a loopback host …` | Клиент регистрирует не-loopback redirect. Добавьте хост в `client_oauth.redirect_hosts`. |
| `invalid_target: resource must be the URL of an MCP endpoint with client_auth: oauth …` | Клиент запросил токен для сервера без `client_auth: oauth` или с опечаткой в URL. |
| Refresh у клиента: `invalid_grant` `upstream login required …` | Ожидаемо: upstream-логин пропал. Claude Code покажет `! Needs authentication`, повторный Authenticate проведёт через логин upstream. |
| Логин по ссылке прошёл, а Claude Code не продолжил | Клиент не обработал `notifications/elicitation/complete`. Повторите запрос: шлюз видит, что логин есть, и пропускает запросы. |
| В stdio ошибка при подключении без ссылки, только `run watchword-gateway login …` | Это первый запуск: инструменты сервера ещё не запомнены. Ссылки нет намеренно: клиент завершает процесс после неудачного `initialize`, и ссылка умерла бы вместе с ним. Выполните `login` или запустите `serve` на порту `redirect_uri`. |

## Файловые ссылки

| Симптом | Причина и решение |
|---|---|
| `curl: (7) Failed to connect to 127.0.0.1 port 3001` из Bash модели на macOS | Песочница не пускает к localhost. Нужен `sandbox.network.allowLocalBinding: true`. |
| То же в devcontainer | Ссылка ведёт на `127.0.0.1`, а в песочнице Linux свой loopback. Задайте `public_base_url: http://watchword-gw:3001` и `allowedDomains: ["watchword-gw"]`. |
| HTTP 404 `link expired or unknown …` | Ссылка истекла (`link_ttl`, срок presign) или шлюз перезапускался. Вызовите `upload_file` или `download_file` заново. |
| HTTP 413 `file too large (max N bytes)` | Файл больше `max_size_bytes` сервера или `max_spool_bytes` (для загрузки без `Content-Length`). |
| HTTP 502 `storage returned HTTP 403: …SignatureDoesNotMatch…` | Истёк presigned URL или сильно расходятся часы. `Content-Type` шлюз ставит сам. |
| HTTP 502 `storage unreachable: …` | Шлюз не видит S3 (закрытая сеть, прокси). Задайте `HTTPS_PROXY` в окружении шлюза или `files.mode: upstream_proxy`. |
| Модель всё ещё видит `amazonaws.com` | Не включён `files.rewrite: true` у этого сервера, или upstream возвращает результат не в формате Watchword. |

## Сессии и сообщения в логе

| Сообщение | Что значит |
|---|---|
| `upstream session lost, re-initializing` | Upstream перезапустился или забыл сессию. Шлюз повторил `initialize` и запрос, клиент этого не заметил. Норма. |
| `upstream rejected credentials, refreshing and retrying` | Upstream ответил 401. Шлюз обновил секрет и повторил запрос. Норма при ротации токенов. |
| `upstream is not available; starting with the remembered tools` | Режим `stdio`: сервер недоступен, старт из запомненных описаний. Причина — в поле `reason`. |
| `connected to the upstream` | Режим `stdio`: связь после такого старта появилась. |
| `cannot save the reply cache; …` | Нет записи в `stdio.cache_dir`. Всё работает, но следующий старт потребует связи с сервером. |
| `session expired (idle)` | Клиент не обращался дольше `session_idle_ttl`. |
| `dropping server message: no client stream is reading` | Сервер прислал уведомление, когда у клиента не было открытого потока. Обычно безвредно. |
| `upstream event stream broke` | Оборвался GET-поток к upstream. Шлюз переподключается сам. |
| `listening on a non-loopback address …` | В Docker это ожидаемо. На хосте проверьте `listen`. |

## stdio-серверы

| Сообщение | Причина и решение |
|---|---|
| `starting npx: exec: "npx": executable file not found in $PATH` | Нет `npx` в `PATH` шлюза (launchd, Docker). Укажите полный путь или соберите образ с `RUNTIME_IMAGE=node:22-alpine`. |
| `ignoring non-JSON line on server stdout` | Сервер пишет логи в stdout. Шлюз их отбрасывает, но такой сервер стоит настроить на stderr. |
| `connection to upstream "x" closed` | Процесс stdio-сервера завершился. Причина — в строках `stdio server stderr` выше в логе. |
| Первое подключение долгое | `npx -y` скачивает пакет. Установите его в образ или прогрейте кэш npm. |

## Тесты шлюза в песочнице Claude Code

`go test ./gateway/...` поднимает локальные серверы. В песочнице без
`sandbox.network.allowLocalBinding: true` тесты падают с `bind: operation not
permitted`.
