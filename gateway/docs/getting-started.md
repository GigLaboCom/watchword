# Быстрый старт

Здесь шлюз запускается на машине разработчика, а Claude Code подключается к
`http://127.0.0.1:3001/mcp/watchword`. Другие варианты описаны в
[deployment.md](deployment.md).

## 1. Собрать

Нужен Go версии не ниже указанной в `go.mod` репозитория (сейчас 1.24).

```bash
git clone https://github.com/GigLaboCom/watchword.git
cd watchword
go build -o ~/.local/bin/watchword-gateway ./gateway/cmd/watchword-gateway
watchword-gateway version
```

Путь модуля (`github.com/watchword/watchword`) не совпадает с адресом
репозитория, поэтому `go install …@latest` не сработает: собирайте из клона.

Вариант без Go — Docker-образ:

```bash
docker build -f gateway/Dockerfile -t watchword-gateway .
```

Дальше для Docker смотрите [deployment.md → Docker](deployment.md#b-docker-на-той-же-машине).

## 2. Написать конфиг

`~/.config/watchword-gateway/config.yaml`:

<!-- config-example -->
```yaml
secrets:
  watchword_token:
    env: WATCHWORD_TOKEN          # или command: / file: / oauth: — см. configuration.md

servers:
  watchword:
    url: "https://watchword.example.com/mcp"
    headers:
      Authorization: "Bearer ${secret:watchword_token}"
    files:
      rewrite: true               # подменять presigned S3 URL на локальные ссылки
```

Остальные ключи можно не задавать. По умолчанию шлюз слушает `127.0.0.1:3001`, а
`watchword` становится сервером по умолчанию, потому что он единственный.

Если сервер использует OAuth, вместо `env:` подставьте блок `oauth:` из
[oauth.md](oauth.md#минимальный-конфиг) и один раз выполните
`watchword-gateway login watchword`.

## 3. Проверить

`check` получает все секреты (значения не печатает), один раз подключается к
каждому серверу и выводит список инструментов:

```console
$ export WATCHWORD_TOKEN=...
$ watchword-gateway check --config ~/.config/watchword-gateway/config.yaml
secret watchword_token      ok    (env WATCHWORD_TOKEN)
server watchword            ok    watchword 1.0.0 (protocol 2025-06-18), 9 tools: delete_entry, get_entry, get_entry_by_word, list_entries, restore_entry, search_entries, search_words, store_entry, update_expiration
```

Это вывод для сервера без S3. Если на сервере Watchword настроен S3, в списке
будут ещё `upload_file` и `download_file`. Если в выводе есть `FAIL`, ищите текст ошибки в
[troubleshooting.md](troubleshooting.md).

## 4. Запустить

```console
$ watchword-gateway serve --config ~/.config/watchword-gateway/config.yaml
level=INFO msg="watchword-gateway listening" version=0.1.0 addr=127.0.0.1:3001 public_base_url=http://127.0.0.1:3001 endpoints=/mcp/watchword default=watchword
```

Путь к конфигу можно передать через `WATCHWORD_GW_CONFIG`, тогда `--config` не нужен.
Автозапуск через launchd или systemd описан в [deployment.md](deployment.md#a-хост-без-docker).

## 5. Подключить Claude Code

```bash
claude mcp add --transport http watchword http://127.0.0.1:3001/mcp/watchword
claude mcp list
# watchword: http://127.0.0.1:3001/mcp/watchword (HTTP) - ✔ Connected
```

На macOS команды Bash в песочнице Claude Code по умолчанию не могут подключаться
к localhost. MCP это не мешает, но файловые ссылки модель скачивает `curl`. Чтобы
они работали, добавьте в `.claude/settings.json`:

```json
{ "sandbox": { "network": { "allowLocalBinding": true } } }
```

Подробнее, в том числе как закрыть модели доступ к конфигу шлюза, — в
[claude-code.md](claude-code.md).

## 6. Убедиться, что всё идёт через шлюз

В сессии Claude Code попросите сохранить и прочитать запись. В логе шлюза появится:

```
level=INFO msg="session opened" server=watchword session=6464d892
```

Если загрузить файл через `upload_file`, модель получит ссылку вида
`http://127.0.0.1:3001/f/…`, а не `https://…amazonaws.com/…`, и в логе будет
`upload done`.

## Дальше

- [deployment.md](deployment.md) — Docker, devcontainer, удалённый хост, stdio.
- [oauth.md](oauth.md) — OAuth с refresh на стороне шлюза.
- [security.md](security.md) — что ещё закрыть, прежде чем доверять настройке.
