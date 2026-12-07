# agy-companion (`agyc`)

`agy-companion` (`agyc`, `agyc.exe` на Windows) — минимальная обёртка для терминального, headless- и ACP-запуска `agy`. Компаньон не разбирает собственные флаги, передаёт все аргументы дочернему `agy` без изменений, сохраняет `cwd` и `stdin`/`stdout`/`stderr` и управляет окружением, бэкапами и локальным прокси.

## Установка

### Из GitHub Releases

Скачайте архив для вашей платформы со страницы [Releases](https://github.com/mcgr0g/agyc/releases) (`darwin/arm64`, `darwin/amd64`, `linux/arm64`, `linux/amd64`, `windows/amd64`, `windows/arm64`).

#### macOS и Linux

```sh
# Пример для macOS Apple Silicon (для других платформ замените имя архива)
mkdir -p "$HOME/.local/bin"
curl -fsSL https://github.com/mcgr0g/agyc/releases/latest/download/agyc-darwin-arm64.tar.gz \
  | tar -xz -C "$HOME/.local/bin" agyc
"$HOME/.local/bin/agyc" --version
```

- При первом запуске с `install_symlink: true` (по умолчанию) `agyc` создаст дефолтный `config.yaml` в `~/.config/agyc/config.yaml` и, если вы положили бинарник в другой каталог, создаст ссылку `~/.local/bin/agyc`.
- Если `~/.local/bin` ещё не в `PATH`, добавьте его в профиль оболочки или передавайте агрегаторам (например, T3 Code) полный путь к `~/.local/bin/agyc`.
- На macOS при скачивании через браузер Gatekeeper может добавить quarantine-атрибут — при необходимости снимите его: `xattr -d com.apple.quarantine ~/.local/bin/agyc`.

#### Windows (PowerShell)

```powershell
# Пример для x64 (для ARM64 используйте agyc-windows-arm64.zip)
$binDir = Join-Path $env:LOCALAPPDATA "agyc\bin"
New-Item -ItemType Directory -Force -Path $binDir | Out-Null
$zipPath = Join-Path $env:TEMP "agyc.zip"
Invoke-WebRequest -Uri "https://github.com/mcgr0g/agyc/releases/latest/download/agyc-windows-amd64.zip" -OutFile $zipPath
Expand-Archive -Path $zipPath -DestinationPath $binDir -Force
Remove-Item $zipPath
& (Join-Path $binDir "agyc.exe") --version
```

- При первом запуске создаётся `%APPDATA%\agyc\config.yaml`. Если запускаете из другого каталога, `agyc.exe` создаст ссылку `%LOCALAPPDATA%\agyc\bin\agyc.exe` (при наличии прав на симлинки или включённого режима разработчика).

#### Проверка контрольной суммы (опционально)

В каждом релизе публикуется `checksums.txt`:

```sh
sha256sum -c checksums.txt --ignore-missing
```

(На macOS используйте `shasum -a 256 -c checksums.txt --ignore-missing`.)

### Сборка из исходников

Требуется Go 1.26+:

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o agyc ./cmd/agyc
```

## Конфигурация (`config.yaml`)

При первом запуске `agyc` создаёт `config.yaml` в пользовательском каталоге конфигурации. Основные параметры:
- `target_path` — явный путь к `agy`, если он не лежит рядом с `agyc`.
- `proxy_url` — внешний HTTP-прокси (`http://...`), передаваемый напрямую дочернему `agy`.
- `upstream_proxy` — внешний upstream (`socks5://`, `http://` или `https://`) для встроенного локального mixed-прокси `agyc`. Нельзя задавать одновременно с `proxy_url`.
- `log_output` — `stderr` (по умолчанию) или путь к файлу журнала компаньона.
- `backup_dir` — каталог локальных копий `agy`.
- `target_version` — пустая строка или строгий SemVer для отката к сохранённой копии.
- `install_symlink` — создавать и обновлять пользовательскую ссылку `agyc` (`true` по умолчанию).

## Переменные окружения

### Окружение дочернего `agy`

Родительское окружение `agyc` не изменяет. Для дочернего процесса `agy` (включая внутренний вызов `--version`):
- Всегда выставляется `AGY_CLI_DISABLE_AUTO_UPDATE=true` (перезаписывает унаследованное значение).
- Если задан `proxy_url` или `upstream_proxy`:
  - предварительно удаляются унаследованные `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `NO_PROXY` независимо от регистра;
  - выставляются `HTTP_PROXY` и `HTTPS_PROXY` (а на Unix также строчные `http_proxy` и `https_proxy`) на `proxy_url` либо на локальный HTTP-адрес `http://127.0.0.1:<port>` (без учётных данных upstream);
  - выставляется `NO_PROXY` (и `no_proxy` на Unix) в `localhost,127.0.0.1,::1`.
- Если оба поля (`proxy_url` и `upstream_proxy`) пустые, прокси-переменные наследуются из окружения без изменений.

### Переменные, используемые самим `agyc`

- Unix: `XDG_CONFIG_HOME` (иначе `~/.config`) для `config.yaml`; `XDG_DATA_HOME` (иначе `~/.local/share`) для каталога бэкапов; `HOME` для пользовательской ссылки `~/.local/bin/agyc`.
- Windows: `APPDATA` и `LOCALAPPDATA` для `config.yaml`, бэкапов и пользовательской ссылки `agyc\bin\agyc.exe`.

## Подключение по ACP

`agyc acp` запускает штатный `agy acp` по `stdin`/`stdout` без PTY и не загрязняет `stdout` служебными сообщениями. Поддерживается подключение в совместимых ACP-клиентах (в частности, **T3 Code** с указанием абсолютного пути к `agyc` и аргумента `acp`).

Подробности по рабочему каталогу, диагностикам, пользовательской ссылке, восстановлению версий и настройке ACP (включая статус `omp.sh`) см. в [руководстве по эксплуатации](docs/ops.md).
