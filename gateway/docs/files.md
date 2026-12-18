# Файловые ссылки

Инструменты Watchword `upload_file` и `download_file` возвращают не сам файл, а
ссылки на него:

- presigned S3 URL — креды на предъявителя, которые остаются в транскрипте;
- если на сервере настроен прокси, ещё и HMAC-ссылки `/dl` и `/ul` через Cloudflare.

При `files.rewrite: true` шлюз заменяет их на локальные ссылки
`<public_base_url>/f/<id>` и сам передаёт байты в хранилище и обратно.

## Что видит модель

Результат `upload_file` после шлюза:

```json
{
  "word": "falcon",
  "id": "4f0c…",
  "upload_url": "http://127.0.0.1:3001/f/Q2xhdWRlLXRlc3Qtb25seQ",
  "filename": "report.pdf",
  "content_type": "application/pdf",
  "max_size_bytes": 1073741824,
  "collision_resolved": false,
  "hint": "Upload the file with: curl -sS -X PUT -T 'report.pdf' 'http://127.0.0.1:3001/f/Q2xhdWRlLXRlc3Qtb25seQ' . This is a local gateway link (valid until 2026-12-18T10:15:00Z); the gateway sets the Content-Type and forwards the bytes to storage."
}
```

Что меняет шлюз:

- `upload_url` / `download_url` → локальная ссылка;
- `proxy_upload_url` / `proxy_url` удаляются;
- `hint` пишется заново: одна команда `curl` на локальный адрес, со сроком действия
  ссылки;
- остальные поля (`word`, `id`, `filename`, …) остаются как есть.

Описания `upload_file` и `download_file` в `tools/list` тоже подменяются, чтобы
модель не читала про S3 и Cloudflare. Свои описания задаются в `tool_descriptions`.

## Загрузка и скачивание

```bash
curl -sS -X PUT -T report.pdf 'http://127.0.0.1:3001/f/<id>'
# {"status":"ok","filename":"report.pdf","bytes":48213}

curl -sS -o report.pdf 'http://127.0.0.1:3001/f/<id>'
```

- Ссылка загрузки принимает `PUT` и `POST` (`curl --data-binary @file` тоже
  работает), ссылка скачивания — только `GET`.
- `Content-Type` для S3 шлюз берёт из поля `content_type` результата
  `upload_file`: S3 проверяет значение, подписанное в URL. Заголовок клиента
  используется, только если этого поля нет.
- Размер сверяется с `max_size_bytes` из результата `upload_file`. Если
  `Content-Length` больше, шлюз отвечает 413 сразу, не читая тело.
- Загрузка без `Content-Length` (chunked, например `curl -T -` из pipe)
  сначала пишется во временный файл, потому что presigned PUT в S3 требует длину.
  Лимит — меньшее из `max_size_bytes` и `files.max_spool_bytes`.
- Скачивание идёт потоком и поддерживает `Range` (`curl -C -`).
- Ссылкой можно пользоваться повторно, пока она не истекла.

## Срок жизни

Ссылка живёт меньшее из двух сроков: `files.link_ttl` (по умолчанию 15 минут) и
срок presigned URL. Ссылки хранятся в памяти шлюза. После истечения срока или
перезапуска шлюза запрос по ссылке получает 404 с текстом `link expired or unknown:
call upload_file/download_file again for a new link`.

## Режимы `files.mode`

| Режим | Куда шлюз отправляет байты | Когда выбирать |
|---|---|---|
| `auto` (по умолчанию) | presigned S3 URL; если хранилище недоступно, скачивание идёт через `/dl` сервера | обычный случай |
| `direct` | только presigned S3 URL | прокси сервера не нужен или не настроен |
| `upstream_proxy` | `/dl` и `/ul` сервера, если они есть в ответе | шлюз не видит S3 (закрытая сеть), а сервер Watchword видит |

`upstream_proxy` работает, потому что HMAC в Watchword подписывает `entry`, `file`
и `exp`, но не хост. Учтите, что этот путь идёт через Cloudflare: он медленнее, а
загрузка ограничена примерно 100 MB.

## Откуда должна открываться ссылка

Ссылку открывает `curl` из Bash модели, а не процесс Claude Code. Поэтому
`public_base_url` должен быть доступен из песочницы Bash:

- на хосте — `http://127.0.0.1:3001`, на macOS плюс `allowLocalBinding`;
- в devcontainer — `http://watchword-gw:3001` плюс `allowedDomains`;
- в режиме `stdio` — случайный порт на `127.0.0.1`.

Подробнее — в [deployment.md](deployment.md) и [claude-code.md](claude-code.md#песочница-bash).
