<div align="center">

<p>
  <a href="README.md">EN English</a> &middot; <strong>RU Русский</strong>
</p>

<img src="assets/banner.png" alt="tw-hls-proxy" width="880">

<p>
  <a href="https://github.com/Larom4ik/tw-hls-proxy/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/Larom4ik/tw-hls-proxy/ci.yml?style=flat-square&label=CI" alt="CI"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.22%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.22+"></a>
  <img src="https://img.shields.io/badge/Windows-10%20%2F%2011%20x64-0078D4?style=flat-square&logo=windows&logoColor=white" alt="Windows 10/11">
  <img src="https://img.shields.io/badge/Proxy-Control%20Plane%20Only-9146FF?style=flat-square" alt="Control Plane Only">
  <img src="https://img.shields.io/badge/MITM-Без%20сертификатов-2563eb?style=flat-square" alt="Zero MITM">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-2ea44f?style=flat-square" alt="MIT License"></a>
</p>

<p>
  <a href="#возможности">Возможности</a> &middot;
  <a href="#быстрый-старт">Быстрый старт</a> &middot;
  <a href="#как-это-устроено">Как устроено</a> &middot;
  <a href="#конфигурация">Конфигурация</a> &middot;
  <a href="#справочник">Справочник</a>
</p>

</div>

---

**tw-hls-proxy** — автономная консольная утилита для Windows для **точечной маршрутизации HLS-манифестов Twitch (Control Plane)** и сетевой диагностики. Вместо прогонки гигабайтов видео через VPN или установки драйверов ядра утилита маршрутизирует только крошечные запросы плейлистов и токенов (~3–15 КБ), оставляя весь видеопоток (`Data Plane`, реальный нативный `1080p60` / `1440p` с CDN) и остальной интернет в режиме `DIRECT`.

---

## Возможности

- **Запуск в 1 клик из коробки (`AutoPool`)**: нажмите **`[1]`**, и `tw-hls-proxy` сам загрузит списки европейских узлов, параллельно проверит реальный HTTP-ответ `usher.ttvnw.net`, чистый TLS до `gql.twitch.tv` и страну выхода (исключая ограниченные регионы), сохранит рабочие узлы в `pool_cache.json` для быстрого повторного запуска, включит фоновый контроль доступности и авто-переключение при обрыве.
- **Поддержка своего прокси (`SOCKS5` / `HTTP` / `HTTPS`) и живая ротация**: в пункте **`[3]`** можно переключиться на собственный прокси-сервер либо мгновенно выбрать/обновить узел `AutoPool` без перезапуска браузера.
- **Один автономный `.exe` (~7.5 МБ)**: написан на Go без внешних зависимостей, без драйверов ядра и **без прав администратора**.
- **Только Control Plane — видео идёт напрямую (`DIRECT`)**: динамический `proxy.pac` направляет в `127.0.0.1:1085` только домены из белого списка (`usher.ttvnw.net`, `gql.twitch.tv`), а видеосегменты (`video-edge-*.abs.hls.ttvnw.net`) и все остальные сайты работают напрямую.
- **Без MITM и без кэша на диск**: чистое `HTTP CONNECT` TCP-туннелирование без расшифровки TLS, без установки корневых сертификатов, без перехвата куки/авторизации и с `0` байт временных видеофайлов.
- **Строгий белый список (Whitelist-Only)**: слушает строго `127.0.0.1:1085` и по умолчанию отклоняет любые запросы вне белого списка (`403 Forbidden`).
- **Отказоустойчивый реестр Windows (Fail-Safe)**: перед изменением `AutoConfigURL` сохраняет исходное значение в `state.json`, мгновенно уведомляет браузеры через WinInet (`InternetSetOptionW`) без их перезапуска, а через `SetConsoleCtrlHandler` гарантированно восстанавливает реестр при закрытии окна `[X]`, `Ctrl+C` или завершении работы Windows.
- **Фактическая сетевая диагностика**: показывает только реальные замеры — статус порта, системный DNS против DoH (Cloudflare `1.1.1.1` / Google `8.8.8.8`) с RTT, `TCP/443 (HTTP/2)` против `UDP/443 (QUIC RFC 9000)` и доступность `usher.ttvnw.net`.

---

## Режимы подключения

Переключаются в любой момент в пункте **`[3] Режим подключения`**:

| Режим | Описание |
| :--- | :--- |
| **`AutoPool`** *(по умолчанию)* | Автоматический подбор, TLS-проверка и ротация зарубежных узлов до `usher.ttvnw.net:443` с резервным пулом на 6 узлов |
| **`Свой прокси`** | Подключение вашего `SOCKS5`, `HTTP` или `HTTPS` сервера (рекомендуемые регионы: NL, DE, FI, SE, PL, UK, US) |

---

## Быстрый старт

1. Запустите `tw-hls-proxy.exe` (права администратора **не требуются**).
2. Нажмите **`[1]`** — в режиме `AutoPool` утилита проверит кэш (`~2.4 сек`) или найдёт свежие зарубежные узлы, поднимет `127.0.0.1:1085` и мгновенно применит PAC в Windows без перезапуска браузера.
3. Откройте стрим на Twitch и загляните в **`[5] Статистика трафика (КБ)`** — вы увидите только килобайты запросов Control Plane, пока настоящий `1080p60`-видеопоток идёт напрямую с CDN Twitch.
4. Нажмите **`[2]`** или **`[0]`** (или закройте крестиком `[X]`), чтобы безопасно остановить прокси и восстановить настройки Windows.

<details>
<summary>Сборка из исходников (Go 1.22+)</summary>

```powershell
git clone https://github.com/Larom4ik/tw-hls-proxy.git
cd tw-hls-proxy

# Запуск модульных тестов
go test -v -count=1 ./...

# Сборка автономного .exe под Windows x64 (<= 10 МБ)
go build -ldflags="-s -w" -o tw-hls-proxy.exe ./cmd/tw-hls-proxy
```

Кросс-компиляция с Linux/macOS:

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o tw-hls-proxy.exe ./cmd/tw-hls-proxy
```

</details>

---

## Как это устроено

```mermaid
flowchart LR
    Browser["Браузер"] -->|Читает proxy.pac| Local["tw-hls-proxy (127.0.0.1:1085)"]
    Browser -->|"Control Plane: usher / gql (~3-15 КБ)"| Local
    Local -->|"HTTP CONNECT / SOCKS5 (без MITM)"| Pool["AutoPool / Свой прокси"]
    Pool --> TwitchCP["usher.ttvnw.net и gql.twitch.tv"]
    Browser -->|"Data Plane: video-edge-*.hls.ttvnw.net (DIRECT)"| CDN["Twitch Video CDN (1080p60)"]
```

- **Почему это возвращает реальный 1080p60**: Twitch ограничивает качество до 720p по GeoIP в ряде регионов (Россия с июня 2025 года, Португалия, точечно Румыния, ранее Южная Корея) именно на уровне выдачи плейлиста Control Plane. Маршрутизация `usher.ttvnw.net` / `gql.twitch.tv` через зарубежный узел возвращает полный исходный `1080p60` / `1440p` плейлист, а видеочанки загружаются напрямую (`DIRECT`).
- **Один локальный порт (`127.0.0.1:1085`)**: одновременно отдаёт `GET /proxy.pac` (`Cache-Control: no-store`) и обрабатывает туннели `HTTP CONNECT` строго по белому списку.
- **Без MITM**: TLS-шифрование идёт напрямую между вашим браузером и Twitch — `tw-hls-proxy` не расшифровывает трафик и не читает куки.
- **Отказоустойчивое завершение**: исходный `AutoConfigURL` сохраняется в `state.json` до включения и автоматически откатывается при выходе, закрытии окна (`CTRL_CLOSE_EVENT`) или следующем запуске после аварийного сбоя.

---

## Конфигурация

Все файлы лежат рядом с `tw-hls-proxy.exe` (открываются через **`[7] Папка конфигов`**):

| Файл | Назначение |
| :--- | :--- |
| `config.toml` | Локальный порт, режим (`auto` / `custom`), адрес узла, строгий белый список, таймауты |
| `domains.txt` | Универсальный список доменов Control Plane (`usher.ttvnw.net`, `*.usher.ttvnw.net`, `usher.twitch.tv`, `gql.twitch.tv`) |
| `domains-user.txt` | Ваши дополнительные домены (не перезаписывается при обновлении) |
| `state.json` | Временная резервная копия `AutoConfigURL` на время работы (удаляется при остановке) |
| `pool_cache.json` | Локальный кэш проверенных узлов `AutoPool` (TTL 6 часов) для быстрого старта |

<details>
<summary>Пример <code>config.toml</code></summary>

```toml
[proxy]
listen_addr = "127.0.0.1:1085"
mode = "auto"
upstream = ""
non_whitelist_mode = "reject"
pac_fail_open = true

[timeouts]
dial_seconds = 10
idle_seconds = 180
diag_seconds = 5
```

</details>

---

## Справочник

### Пункты меню

| Клавиша | Действие |
| :--- | :--- |
| `[1]` | Включить прокси и применить PAC в Windows |
| `[2]` | Выключить прокси и восстановить настройки реестра |
| `[3]` | Сменить режим подключения (`AutoPool` / `Свой прокси`) |
| `[4]` | Диагностика сети (порт, DNS vs DoH, TCP/443 HTTP/2 vs UDP/443 QUIC, `usher`) |
| `[5]` | Статистика текущей сессии (загрузки PAC, запросы, TX/RX в КБ) |
| `[6]` | Настройки (`Строгий белый список 403`, `Fail-open PAC`, локальный порт) |
| `[7]` | Открыть папку конфигов в Проводнике |
| `[8]` | Аварийный сброс настроек прокси Windows в `DIRECT` |
| `[0]` | Выход с автоматическим отключением PAC |

### Флаги командной строки

```powershell
tw-hls-proxy.exe --version       # Показать версию и выйти
tw-hls-proxy.exe --reset-proxy   # Аварийно сбросить AutoConfigURL и ProxyEnable в DIRECT
```

---

## Лицензия

MIT — подробнее в [LICENSE](LICENSE).
