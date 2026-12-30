# CLI и HTTP API

Ключи конфига и полный пример конфигурации — в
[справочнике конфигурации](configuration.md#полный-пример).

## Команды

```
watchword-gateway serve  [--config FILE] [--listen ADDR] [--public-base-url URL]
watchword-gateway stdio  [--config FILE] [--server NAME]
watchword-gateway login  [--config FILE] [--device] SECRET
watchword-gateway check  [--config FILE]
watchword-gateway version
```

| Команда | Что делает | Код выхода |
|---|---|---|
| `serve` | HTTP-фронтенд: MCP, файловые ссылки, OAuth-логин, health. Работает до SIGINT или SIGTERM, затем закрывает все сессии. | 0 при штатной остановке |
| `stdio` | Одна MCP-сессия через stdin/stdout, для клиентов, которые сами запускают сервер. Файловые ссылки — на отдельном листенере `stdio.files_listen`. | 0, когда stdin закрыт |
| `login` | Одноразовый OAuth-логин для секрета `SECRET`. Без `--device` — браузер с redirect на `redirect_uri`, с `--device` — device flow. | 0 после сохранения токенов |
| `check` | Получает каждый секрет, подключается к каждому серверу (`initialize` + `tools/list`) и печатает результат. Значения секретов не печатаются. | 1, если хоть что-то `FAIL` |
| `version` | Печатает версию. | 0 |

Флаги пишутся **до** позиционных аргументов: `login --device watchword`, а не
`login watchword --device`.

| Флаг | Переменная окружения | Для команд |
|---|---|---|
| `--config` | `WATCHWORD_GW_CONFIG` | все, кроме `version` |
| `--listen` | `WATCHWORD_GW_LISTEN` | `serve` (и порт `redirect_uri` по умолчанию) |
| `--public-base-url` | `WATCHWORD_GW_PUBLIC_BASE_URL` | `serve` |
| `--server` | — | `stdio` |
| `--device` | — | `login` |

Явно указанный флаг важнее переменной окружения, а оба — важнее значения в файле.

### Один сервер без конфига

`--url` заменяет файл конфигурации во всех командах:

```
watchword-gateway stdio (--url URL | --url-env NAME) [--server NAME] [--rewrite-files]
    [--token-file FILE | --token-env NAME | --token-command CMD | --oauth [--scopes "A B"]]
```

| Флаг | Что делает |
|---|---|
| `--url` | MCP-адрес сервера. Вместе с `--config` — ошибка, а `WATCHWORD_GW_CONFIG` он перекрывает. |
| `--url-env` | То же, но адрес берётся из переменной окружения с этим именем. Тогда его нет ни в настройках клиента, ни в списке процессов, ни в ошибках. |
| `--server` | Имя сервера, по умолчанию `watchword`. |
| `--token-file` | Файл с bearer-токеном. Перечитывается при каждом запросе. |
| `--token-env` | Имя переменной окружения с токеном. |
| `--token-command` | Команда для `/bin/sh -c`, которая печатает токен. |
| `--oauth` | OAuth-логин. Сервер авторизации шлюз находит сам, клиента регистрирует динамически. Если IdP так не умеет, нужен конфиг с `client_id`. |
| `--scopes` | Scopes для `--oauth`, через пробел или запятую. |
| `--rewrite-files` | То же, что `files.rewrite: true`. |

Флага для самого токена нет намеренно: аргументы видны в списке процессов и
остаются в настройках клиента. Без токена и без `--oauth` запросы уходят без
`Authorization`.

Логин для `--oauth` — с теми же флагами, имя секрета не нужно:

```bash
watchword-gateway login --url https://watchword.example.com/mcp --oauth --scopes "offline_access"
```

Токены хранятся отдельно для каждого адреса, поэтому логин из файла конфигурации
здесь не подхватится.

## HTTP-эндпоинты (`serve`)

Все эндпоинты проверяют заголовок `Host`. Все, кроме `GET /oauth/…`, проверяют и
`Origin` (см. [security.md](security.md#защита-от-браузера)).

| Метод и путь | Назначение |
|---|---|
| `POST /mcp/<server>` | MCP Streamable HTTP: запросы, уведомления, ответы клиента. Первый запрос без `Mcp-Session-Id` должен содержать `initialize`. |
| `GET /mcp/<server>` | SSE-поток сообщений сервера для сессии. Нужен `Accept: text/event-stream`. Каждые 25 с шлюз отправляет ping-комментарий. |
| `DELETE /mcp/<server>` | Закрыть сессию (и сессию upstream или stdio-процесс). |
| `… /mcp` | То же для `default_server`. |
| `GET /f/<id>` | Скачать файл по ссылке из `download_file`. |
| `PUT` / `POST /f/<id>` | Загрузить файл по ссылке из `upload_file`. |
| `GET /oauth/login/<secret>` | Начать OAuth-логин (redirect на IdP). |
| `GET /oauth/callback` | Redirect от IdP. |
| `GET /.well-known/oauth-protected-resource/mcp/<server>` | RFC 9728 metadata сервера с `client_auth: oauth`. Без суффикса и с `/mcp` — для `default_server`. |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 metadata шлюза как authorization server. |
| `POST /oauth/client/register` | RFC 7591: регистрация клиента. Только `application/json`, redirect URI — loopback или `client_oauth.redirect_hosts`. Ответ 201. |
| `GET /oauth/client/authorize` | Авторизация клиента: PKCE S256, параметр `resource` — URL сервера. При необходимости проводит браузер через логин upstream. |
| `POST /oauth/client/token` | Гранты `authorization_code` и `refresh_token`. Refresh отклоняется с `invalid_grant`, пока нужен логин upstream. |
| `GET /healthz` | `{"status":"ok","version":"0.1.0","servers":["watchword"],"sessions":1}` |

Эндпоинты `/.well-known/…` и `/oauth/client/…` есть, только если хотя бы у
одного сервера `client_auth: oauth` (см. [client-login.md](client-login.md)).

Ответ на `POST /mcp`:

- только уведомления или ответы клиента — `202 Accepted` без тела;
- есть запросы, и пришли только ответы на них — `application/json`;
- сервер прислал своё сообщение до ответа (уведомление о прогрессе, лог,
  запрос к клиенту) — шлюз переходит на `text/event-stream`;
- пакетный запрос (JSON-массив) — ответы тоже приходят массивом.

## Коды ответов

| HTTP | Когда |
|---|---|
| 400 | Тело не JSON; первый запрос без `Mcp-Session-Id` не `initialize` (JSON-RPC `-32600`). |
| 401 | `client_auth: local_token`, а клиент не прислал `local_token` или прислал неверный. `client_auth: oauth`: нет токена шлюза, он неверен или истёк, или нужен логин upstream; в `WWW-Authenticate` есть `resource_metadata`. |
| 403 | `Host` или `Origin` не разрешены. |
| 404 | Неизвестный `<server>`; неизвестная или закрытая сессия (JSON-RPC `-32001`, клиент должен заново отправить `initialize`); файловая ссылка истекла. |
| 405 | Метод не подходит для пути или для файловой ссылки. |
| 406 | `GET /mcp` без `Accept: text/event-stream`. |
| 413 | Тело больше `max_request_bytes`; файл больше `max_size_bytes` или `max_spool_bytes`. |
| 415 | `POST /mcp` без `Content-Type: application/json`. |
| 502 | Не запустился stdio-сервер или не удалось получить секреты для его `env`; хранилище не ответило на запрос к `/f/`. |
| 503 | Достигнут `max_sessions` для сервера. |

Ошибки HTTP-upstream, в том числе при самом `initialize`, приходят не HTTP-кодом,
а ответом JSON-RPC с кодом `-32000` и понятным текстом. Например: `upstream "watchword"
returned HTTP 500: …` или `cannot call upstream "watchword": …`. Если в конце стоит
`Nothing was sent to the server; try again later`, вызов до сервера не дошёл и
его можно спокойно повторить.

Если нужен логин в upstream, ответ зависит от `login_prompt`
([client-login.md](client-login.md#login_prompt)):

| JSON-RPC код | Когда |
|---|---|
| `-32000` | Ошибка со ссылкой: `The MCP server "x" needs you to log in (…). To log in, open <ссылка> …`. |
| `-32042` | URL elicitation (клиент объявил `capabilities.elicitation.url`): ссылка в `error.data.elicitations[0].url`. После логина шлюз шлёт `notifications/elicitation/complete`. |

## Заголовки к upstream (HTTP)

Шлюз отправляет `Content-Type`, `Accept`, `Mcp-Session-Id`,
`MCP-Protocol-Version`, `User-Agent: watchword-gateway/<версия>` и всё из
`servers.<name>.headers`. Заголовки из `headers` применяются последними и могут
перекрыть остальные. Заголовки клиента не пересылаются.
