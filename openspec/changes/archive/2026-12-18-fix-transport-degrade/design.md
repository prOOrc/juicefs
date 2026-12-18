# Design: fix-transport-degrade

Related Requirements: ADR-005#Решение, SRS-001#§10.1 (NFR-SEC-1 — не затрагивается),
`domain-cfapi-provider` «Гидратация по требованию», «Выгрузка новых и изменённых
файлов», «Терминальность FETCH-гидрации». Мотивация — proposal.md (Why).

Ссылки на стандартную библиотеку даны по toolchain go1.26.5 (go.mod:3), которая
лежит в кэше модулей:
`C:/Users/iobukhov/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.5.windows-amd64/src/`
(ниже — `$GOROOT/src/`). Ссылки `path:line` по репозиторию — на HEAD 86c1b2ba.

## Context

Мотивация — proposal.md. Здесь только то, что нашла сверка коммита с кодом: три
утверждения в комментариях фикса (pkg/object/restful.go:152-158, :161-163,
:190-194) не соответствуют факту. Исполнитель и ревьюер не должны на них
опираться.

1. **«the SDK retries on a fresh connection» — нет.** `s3client` строится с
   `options.RetryMaxAttempts = 1` (pkg/object/s3.go:593): одна попытка, повторов
   в SDK нет. Остальные SDK бэкендов настроены так же (minio.go:102, oos.go:101,
   oss.go:443, eos.go:91, qiniu.go:228, scw.go:88, space.go:80, wasabi.go:78,
   obs.go:431). Повторы делают `pkg/chunk` и `pkg/vfs` — см. Architectural
   Context и таблицу вызывателей в Risks.
2. **«TCP KeepAlive был отключён» — нет.** `net.Dialer.KeepAlive == 0` означает
   «пробы включены, период по умолчанию 15 секунд»; отключение — только
   отрицательное значение (`$GOROOT/src/net/dial.go:172-182`,
   `net/tcpsock.go:289-305`). Исходный диалер `&net.Dialer{Timeout: time.Second *
   10}` keep-alive уже включал. Значение 30 секунд из коммита слабее прежнего
   поведения (простой до первой пробы вдвое дольше) и заменяется на 15 секунд
   (D6). Носитель исправления — срок жизни соединения, а не keep-alive.
3. **«Keep-alive probes drop a dead peer in ~60-90s» — не подтверждается.** С
   Idle 15 с интервал и число проб остаются стандартными: 15 с и 9
   (`$GOROOT/src/net/dial.go:17-27`), то есть детект мёртвого пира ≈ 15 + 15×9 =
   150 с на платформах с настраиваемым числом проб. Число из комментария
   удаляется, в спеку и документацию не попадает.

## Architectural Context

**Транспорт.** `pkg/object/restful.go` без build-тегов; `init()` (:189-233)
создаёт единственный пакетный `httpClient` (:38): `http.Transport` с
`ProxyFromEnvironment`, `TLSHandshakeTimeout` 20 с (:199),
`ResponseHeaderTimeout` 30 с (:200), `IdleConnTimeout` 300 с (:201),
`MaxIdleConnsPerHost` 500 (:202), собственным `DialContext` (:205-227) и
`TLSClientConfig` (:229); `http.Client.Timeout` 1 ч (:231). Собственный
`DialContext` плюс `TLSClientConfig` без `ForceAttemptHTTP2` => HTTP/2 не
включается автоматически (`$GOROOT/src/net/http/transport.go:477-482`): транспорт
работает по HTTP/1.1, одно соединение обслуживает один запрос в момент времени.
Срок жизни соединения закрывает ровно один запрос.

`DialContext` сегодня: `net.SplitHostPort` (:206); для IP-литерала — прямой
`dialer.DialContext` без обёртки (:210-211); иначе `resolver.Fetch` (:213,
dnscache, :37) → `splitIPsByVersion` (:220) → `dialParallel` (:221; реализация
:57-127, внутри `dialRandom` :129-150) → обёртка `lifetimeConn` (:225).

**Пул отдаёт самое свежее из свободных соединений** (LIFO,
`$GOROOT/src/net/http/transport.go:1199-1204`), а `IdleConnTimeout` закрывает
только простаивающие (:1164). До фикса непрерывно занятое соединение не
закрывалось никогда, и повтор запроса мог получить любое состарившееся
соединение из пула.

**Коммит фикса** (pkg/object/restful.go): `connMaxLifetime` (:159),
`lifetimeConn` (:164-168), `Read`/`Write` с проверкой срока (:170-182),
`expire` (:184-187), `KeepAlive: 30 * time.Second` (:195).

**Data path клиентского движка и бюджеты повторов.** `clouddrive serve` →
`buildCloudDriveStack` (cmd/clouddrive.go:1245): `getDefaultChunkConf(format)`
(:1257) → `NewReloadableStorage` (:1275; cmd/mount.go:514) →
`chunk.NewCachedStore` (:1370) → `registerMetaMsg` (:1371; cmd/mount.go:332) →
`fs.NewFileSystem` (:1384). `pkg/cfprovider` не импортирует `pkg/object` и
`pkg/chunk` — идёт через `pkg/fs`.

| Слой | Что ограничивает | Точка |
|---|---|---|
| транспорт | срок жизни соединения 5 мин; таймаут заголовка ответа 30 с; запрос 1 ч | pkg/object/restful.go:159, :200, :231 |
| SDK | одна попытка, повторов нет | pkg/object/s3.go:593 |
| chunk store, запись | тело = один блок (≤ `BlockSize`); попытка ≤ `PutTimeout`; попыток `MaxRetries + 1`, пауза `try*try` секунд | pkg/chunk/cached_store.go:393-415, :437-493 (:474-479), :495-587, :67-73 |
| chunk store, чтение | ranged-GET или целый блок; попытка ≤ `GetTimeout`; повтор — верхним слоем | pkg/chunk/cached_store.go:830-881 (:850-858), :883-923 (:911-913), :958-986 |
| vfs reader | повтор блока до `maxRetries` с паузой `retry_time` | pkg/vfs/reader.go:165-244 (:236-242), :158-163, :783 |
| vfs writer | ожидание выгрузки слайсов ≥ 5 мин | pkg/vfs/writer.go:613-659 (:620-623) |

Конфигурация движка жёсткая, флагами не переопределяется:
`getDefaultChunkConf` (cmd/object.go:485-501) задаёт `GetTimeout` = 1 мин,
`PutTimeout` = 1 мин, `MaxRetries` = 10, `MaxUpload` = 50, `MaxDownload` = 200,
`BlockSize` из формата.

**Один объект = один блок.** `wSlice.upload` кладёт `blockSize(indx)` байт
(pkg/chunk/cached_store.go:67-73, :495-497). Компакция работает с буфером чанка
64 МиБ (`chunkSize`, :40), но пишет новый чанк через `store.NewWriter` /
`store.NewWriterWithKey` (pkg/vfs/compact.go:105, :107) — объекты снова
блочные. «Слайс до 64 МиБ» — размер слайса и буфера, а не HTTP-запроса. Одиночный
запрос данных движка — не больше блока (4 МиБ по умолчанию) и не дольше 60 секунд.

## Component Map

| Компонент | Расположение | Роль в change |
|---|---|---|
| `httpClient` | pkg/object/restful.go:38, :196-232 | единый HTTP-клиент пакета; состав и параметры не меняются |
| `tcpKeepAlive`, `newDialer` | pkg/object/restful.go (новые; сейчас локальная переменная :195) | диалер: `Timeout` 10 с, `KeepAlive` 15 с |
| `dialContext` | pkg/object/restful.go (новая; сейчас замыкание :205-227) | установка соединения; единственный выход с обёрткой |
| `ConnMaxLifetime`, `lifetimeConn`, `expire` | pkg/object/restful.go:159-187 | срок жизни и закрытие соединения |
| `resolver`, `dialParallel`, `dialRandom`, `splitIPsByVersion` | pkg/object/restful.go:37, :57-150, :40-51 | не меняются |
| `s3client`, `newS3` | pkg/object/s3.go:53, :494-630 | получает `httpClient` (:431, :627); не меняется |
| `cachedStore`: `Config`, `NewCachedStore`, `upload`, `put`, `loadRange`, `load` | pkg/chunk/cached_store.go:662-672, :1006-1019, :437-493, :393-415, :830-881, :883-923 | бюджеты и повторы запросов данных; не меняется, только тест инварианта |
| `sliceReader.run`, `retry_time` | pkg/vfs/reader.go:165-244, :158-163 | повторы чтения; не меняется |
| `getDefaultChunkConf` | cmd/object.go:485-501 | конфиг движка; не меняется, только тест инварианта |
| `buildCloudDriveStack`, `storageHolder` | cmd/clouddrive.go:1245-1399, :1323 | сборка движка; не меняется |

## Target Code

Целевое состояние изменяемого блока `pkg/object/restful.go` (остальное в файле
не меняется). Имена `tcpKeepAlive`, `newDialer`, `dialContext`, `ConnMaxLifetime`
в пакете сегодня отсутствуют — вводятся этим change; `lifetimeConn` уже есть.

```go
// tcpKeepAlive is the TCP keep-alive probe period for object-storage
// connections. Go enables keep-alive by default (15s when KeepAlive is zero);
// the value is pinned explicitly and must not exceed the net.Dialer default,
// so keep-alive is never weaker than the default behaviour.
const tcpKeepAlive = 15 * time.Second

// ConnMaxLifetime is the maximum age of one object-storage connection: the
// first Read or Write after this age closes the connection. It must stay at
// or above four data-request budgets (GetTimeout/PutTimeout, 60s by default)
// so that a request aborted by the expiry always fits into a fresh connection.
const ConnMaxLifetime = 5 * time.Minute

// lifetimeConn closes the underlying connection at the first Read or Write
// after deadline. The data layer repeats the aborted request on a new one;
// the SDK does not retry (RetryMaxAttempts = 1 in s3.go).
type lifetimeConn struct {
	net.Conn
	deadline time.Time
	once     sync.Once
}

func (c *lifetimeConn) Read(b []byte) (int, error) {
	if time.Now().After(c.deadline) {
		c.once.Do(c.expire)
	}
	return c.Conn.Read(b)
}

func (c *lifetimeConn) Write(b []byte) (int, error) {
	if time.Now().After(c.deadline) {
		c.once.Do(c.expire)
	}
	return c.Conn.Write(b)
}

// expire aborts the connection at once: blocked Read and Write calls return
// net.ErrClosed. expire adds no delay of its own; the data-layer backoff
// (try*try seconds, pkg/chunk/cached_store.go) still applies.
func (c *lifetimeConn) expire() {
	_ = c.Conn.Close()
}

func newDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, KeepAlive: tcpKeepAlive}
}

// dialContext is the DialContext of the shared transport. Every successfully
// dialed connection leaves through one exit point wrapped with lifetimeConn.
func dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := newDialer()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	var conn net.Conn
	if ip := net.ParseIP(host); ip != nil {
		conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	} else {
		ips, ferr := resolver.Fetch(host)
		if ferr != nil {
			return nil, ferr
		}
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		ipv6, ipv4 := splitIPsByVersion(ips)
		conn, err = dialParallel(ctx, dialer, network, ipv6, ipv4, port)
	}
	if err != nil {
		return nil, err
	}
	return &lifetimeConn{Conn: conn, deadline: time.Now().Add(ConnMaxLifetime)}, nil
}

func init() {
	httpClient = &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   time.Second * 20,
			ResponseHeaderTimeout: time.Second * 30,
			IdleConnTimeout:       time.Second * 300,
			MaxIdleConnsPerHost:   500,
			ReadBufferSize:        32 << 10,
			WriteBufferSize:       32 << 10,
			DialContext:           dialContext,
			DisableCompression:    true,
			TLSClientConfig:       &tls.Config{},
		},
		Timeout: time.Hour,
	}
}
```

## Execution Flow

1. **Установка соединения** (`dialContext`): адрес без порта → ошибка; имя хоста
   без IP → `resolver.Fetch` → `dialParallel`; IP-литерал → прямой
   `dialer.DialContext`; после — всегда обёртка `lifetimeConn` с
   `deadline = now + ConnMaxLifetime`. Ошибка диала возвращается как есть, без
   обёртки.
2. **Запрос на соединении моложе срока.** `Read`/`Write` проверяют срок, не
   истёк — вызов уходит в обёрнутое соединение без изменений.
3. **Истёкшее свободное соединение.** В пуле свободных соединений блокированный
   `Read` уже выполняется внутри обёрнутого соединения и проверку срока не
   повторяет. Следующий запрос начинается с `Write` → `expire` → `Close`.
   Транспорт видит ошибку записи на реюзнутом соединении до отправки байтов и
   повторяет запрос на новом соединении, если у запроса нет тела или тело можно
   перечитать (`nothingWrittenError`,
   `$GOROOT/src/net/http/transport.go:842-846`, :2277-2280). Запрос без тела —
   GET, HEAD, DELETE, List — повторяется транспортом сам; вызывающий код ошибки
   не видит.
4. **Истёкшее занятое соединение.** Запрос, перешедший возраст 5 минут,
   обрывается на ближайшем `Read`/`Write`; заблокированные вызовы возвращают
   `net.ErrClosed`. Транспорт возвращает ошибку вызывающему коду без повтора
   (байты уже отправлены).
5. **Повтор в слое данных.** Запись: `store.upload` повторяет блок на другом
   соединении, всего `MaxRetries + 1` попыток, каждая ≤ `PutTimeout`
   (pkg/chunk/cached_store.go:474-486, :402-414). Чтение: `sliceReader.run`
   повторяет блок до `maxRetries` (pkg/vfs/reader.go:236-242). Операции
   идемпотентны на уровне объекта (тот же ключ, тот же блок).
6. **HTTPS.** TLS-слой транспорта оборачивает соединение сверху; `Read`/`Write`
   TLS-записей проходят через обёртку — срок действует и для HTTPS.
   Keep-alive задаётся на сокете диалером и обёрткой не затрагивается.

## Invariants

- **I1.** Соединение с объектным хранилищем не живёт дольше `ConnMaxLifetime`
  (5 минут) с момента установки: первый `Read`/`Write` после срока закрывает его.
- **I2.** Истёкшее соединение закрывается ровно одним `Close` при любых
  сочетаниях последовательных и параллельных `Read`/`Write`.
- **I3.** До истечения срока обёртка прозрачна: байты, ошибки и дедлайны
  проходят в обёрнутое соединение без изменений.
- **I4.** Обёртка стоит на каждом соединении, созданном общим транспортом — по
  имени хоста (через dnscache) и по IP-литералу. Ошибка диала возвращается без
  обёртки.
- **I5.** `ConnMaxLifetime` ≥ 4 × `PutTimeout` и ≥ 4 × `GetTimeout` при
  конфигурации по умолчанию (300 с против 4 × 60 с). Пока выполняется, запрос,
  прерванный сроком, успевает завершиться на другом соединении, а лайвлок
  «каждая попытка короче остатка срока» исключён бюджетом попыток.
- **I6.** Период TCP keep-alive проб не превышает стандартный период
  `net.Dialer` (сегодня 15 секунд): keep-alive не слабее поведения до фикса.
- **I7.** Политика retry не меняется ни на одном слое: SDK — одна попытка
  (pkg/object/s3.go:593), запись — `MaxRetries + 1`, чтение — `maxRetries`.
  Единственный «новый» повтор — транспортный, и только для запроса, начатого на
  истёкшем свободном соединении, когда байты ещё не отправлены (Execution Flow,
  п. 3). Вызовы вне retry-циклов chunk store при обрыве в процессе получают одну
  неудачную попытку — обработка перечислена в Risks.
- **I8.** Состав и параметры `http.Transport`, кроме `DialContext`, прежние.
- **I9.** `pkg/meta` семантики не касается; parity движков метаданных (AGENTS.md,
  «Agent boundaries») не затрагивается.

## Goals / Non-Goals

**Goals:**

- Повтор запроса данных всегда попадает на соединение моложе 5 минут.
- Поведение транспорта проверяется юнит-тестами без сети и таймингов стенда.
- Связь «срок жизни ≥ бюджет запроса» закреплена тестом, а не комментарием.
- Keep-alive не слабее стандартного поведения Go.
- Комментарии в коде соответствуют факту.

**Non-Goals** (помимо proposal.md):

- Не менять `http.Transport` на собственный пул соединений.
- Не вводить конфигурируемость срока жизни и периода keep-alive.
- Не добавлять повторы для вызовов вне chunk store.
- Не добавлять диагностику истечения (лог-маркер, метрику) — D10.

## Decisions & Rationale

### D1. Delta — новая capability `object-transport-liveness`

Транспорт один для всех потребителей `pkg/object` (движок CfAPI, mount,
gateway, sync, SDK прочих бэкендов), то есть сквозной; по openspec/config.yaml
(правило specs) сквозные capability именуются без префикса `domain-`. Purpose
`domain-cfapi-provider` ограничивает её биндингом `pkg/cfapi` и провайдером
`pkg/cfprovider`; требование к транспорту внутри неё скрыло бы влияние на
gateway и mount. `skip_specs` неприменим — поведение меняется. Альтернатива
«ADDED в `domain-cfapi-provider`» отклонена; если владелец решит иначе, тот же
текст delta переносится в `specs/domain-cfapi-provider/spec.md` без изменений.
Решение оркестратора: имя принято.

### D2. Срок проверяется на каждом `Read`/`Write`, обрыв активного запроса допустим

Допустим по пределам слоя данных: тело запроса — один блок (4 МиБ; при компакции
объекты тоже блочные — Architectural Context), попытка ≤ 60 с, повтор идемпотентен
и ограничен `MaxRetries + 1` (I5, I7). Убрать обрыв в процессе («проверять только
на границе запроса», «не рвать активную передачу») на уровне `net.Conn` нельзя:

- у свободного соединения HTTP/1.1 всегда есть горутина транспорта, блокированная
  в `Read`; признак «запрос не выполняется» через отсутствие чтения не наблюдаем;
- приближение «нет I/O N секунд» выводит из-под удара именно живой, но задушенный
  поток (I/O идёт постоянно), то есть целевой симптом инцидента;
- проверка при выдаче соединения через `httptrace.GotConn` опирается на
  внутренности транспорта и не даёт отказа от соединения до записи запроса.

Альтернатива «обрывать по пропускной способности» — измерительное окно и вторая
очередь трека скорости; вне change. Цена обрыва в процессе: у непрерывно занятого
соединения один запрос за срок жизни обрывается (переходит в лишнюю попытку с
паузой `try*try` секунд и в `objectReqErrors`, pkg/chunk/cached_store.go:411, :875).

### D3. Инвариант «срок жизни ≥ 4 бюджетов запроса»

300 с / 60 с = 5. Порог 4 оставляет запас в один бюджет на запрос, перешагнувший
границу срока. Оценка для худшего случая (все свободные соединения равномерно
состарены, новые не диалятся): попытка обрывается с вероятностью ≤ 60/300 = 1/5,
все 11 попыток записи — ≤ (1/5)^11 ≈ 2·10⁻⁸. Инвариант проверяется тестом в
`pkg/chunk` (дефолты `NewCachedStore`, cached_store.go:1011-1019) и в `cmd`
(конфиг движка, cmd/object.go:490-491), а не дублированием чисел в `pkg/object`.

### D4. `expire` — ровно один `Close`, без `SetDeadline`

Сейчас `expire` ставит дедлайн `now+5s` и сразу закрывает (restful.go:184-187):
дедлайн мёртвый, «льготные 5 секунд» не работают. Альтернативы: оставить как
есть — вводит в заблуждение; честный льготный период (`Close` через 5 с в
горутине) — задерживает обрыв до 5 с, добавляет горутину на соединение и
недетерминизм в тестах, пользы не даёт: запрос обязан упасть сразу, чтобы повтор
стартовал на свежем соединении; для свободных соединений сам транспорт
закрывает их обычным `Close` (`$GOROOT/src/net/http/transport.go:1164`).
Решение: `sync.Once` + единственный `Close`.

### D5. Обёртка на единственном выходе `dialContext` — обе ветки

В коммите обёрнут только путь через резолвер (:221-226); ветка IP-литерала
(:210-211) возвращает соединение без обёртки: хранилище, адресованное IP, срока
жизни не получает, и требование «все соединения ограничены сроком» не выполнено.
`dialContext` выносится в именованную функцию, обе ветки сходятся в одну точку с
обёрткой. Поведение резолвера и `dialParallel` не меняется. Решение оркестратора.

### D6. `KeepAlive: 15 * time.Second` — явно, равно стандартному периоду

До фикса keep-alive был включён стандартным значением (Context, п. 2). 30 секунд
из коммита — слабее (простой до первой пробы вдвое дольше). Требование владельца
фикса: keep-alive не слабее дефолта Go. Явные 15 секунд равны дефолту
(`$GOROOT/src/net/dial.go:20`), проверяются одним сравнением поля диалера и не
дрейфуют при смене toolchain. Альтернатива «вернуть нулевое значение и положиться
на дефолт» проще и не может быть слабее дефолта по построению, но не фиксирует
намерение, а её единственная проверка — утверждение о нулевом поле. Ограничение
выбранного варианта: если дефолт Go когда-нибудь уменьшится, константу нужно
уменьшить следом — записано в комментарии у константы.

### D7. `RetryMaxAttempts = 1` не меняется; повтор остаётся в слое данных

Повтор на уровне SDK означал бы двойные повторы с `MaxRetries + 1` слоя данных и
скрытые повторы неидемпотентных операций. Верный источник ретраев — `pkg/chunk`
(`MaxRetries`, дефолт 10 — pkg/chunk/cached_store.go:476, :1011-1012) и
`pkg/vfs` (`io-retries`). Для вызовов вне этих циклов транспорт добавляет
повтор только в случае «истёкшее свободное соединение, байты не отправлены»
(Execution Flow, п. 3); при обрыве в процессе они получают одну неудачную попытку
— вызыватели и их обработка перечислены в Risks.

### D8. Именованные `newDialer`, `dialContext` и экспорт `ConnMaxLifetime`

Без этого поведение недоступно тестам: диалер — локальная переменная `init()`,
функция диала — замыкание, константа неэкспортируемая. Экспорт нужен только ради
тестов инварианта в `pkg/chunk` и `cmd` (D3).

### D9. Проверка по факту вызова, а не таймер

Таймер `time.AfterFunc` на каждое соединение закрыл бы истёкшее свободное
соединение раньше, но добавляет таймер и горутину-колбэк на соединение и
недетерминизм в тестах. Выгода мала: свободное соединение закрывается
`IdleConnTimeout` 300 с. Оставлена проверка в `Read`/`Write`: детерминирована,
один `time.Now()` на вызов.

### D10. Без логирования и метрик

Маркер истечения помог бы стендовой диагностике, но раздувает change; повторная
попытка уже видна в Debug-логах слоя данных (pkg/chunk/cached_store.go:487).
Подтверждение на стенде — по скорости (tasks.md, группа 4).

## Testing

Новые тесты `pkg/object` добавляются в существующий `pkg/object/restful_test.go`
(файл без build-тегов), последовательно, без `t.Parallel()`. Глобальный
`httpClient` тесты не меняют: HTTP-уровневый тест строит собственный
`http.Transport` без `Proxy`. Фейк — `closeCountingConn` (счётчик `Close`
поверх `net.Conn`, объявляется в `restful_test.go`).

| Тест | Что проверяет |
|---|---|
| `TestLifetimeConnTransparentBeforeDeadline` | до срока `Read`/`Write` проходят в обёрнутое соединение (`net.Pipe`), `Close` не вызван |
| `TestLifetimeConnReadAfterDeadlineClosesConn` | `Read` после срока возвращает ошибку, `Close` вызван ровно один раз |
| `TestLifetimeConnWriteAfterDeadlineClosesConn` | то же для `Write` |
| `TestLifetimeConnClosesUnderlyingConnExactlyOnce` | 64 горутины (32 читателя + 32 писателя) по 100 вызовов `Read`/`Write` после срока — `Close` ровно один раз |
| `TestDialContextWrapsEveryConnWithLifetime` | таблица «IP-литерал / `localhost`»: результат — `*lifetimeConn` со сроком около 5 минут; слушатель — существующий `startTCPListener` (restful_test.go:28) |
| `TestDialContextDialErrorPassesThrough` | таблица «адрес без порта / `127.0.0.1:0`»: ошибка, соединение `nil` |
| `TestClientRequestSurvivesExpiredIdleConn` | `httptest.Server` + транспорт с обёрткой и сроком 2 с; таблица методов GET / HEAD / DELETE: первый запрос — 200; после 2.5 с простоя второй — 200 на новом соединении (2 установки) |
| `TestNewDialerEnablesTCPKeepAlive` | `newDialer()`: `KeepAlive == 15s`, `Timeout == 10s` |
| `pkg/chunk/cached_store_test.go::TestRequestTimeoutsFitObjectConnMaxLifetime` | дефолты `NewCachedStore` (нулевые таймауты в конфиге → 60 с, pkg/chunk/cached_store.go:1014-1019): `object.ConnMaxLifetime ≥ 4 × PutTimeout` и `≥ 4 × GetTimeout` |
| `cmd/object_test.go::TestDefaultChunkConfFitsObjectConnMaxLifetime` | то же для `getDefaultChunkConf(&meta.Format{BlockSize: 4096})` |

Тесты `pkg/object` под тегами движка запускаются **без** `nowebdav`:
с этим тегом тестовый пакет не собирается — pre-existing (`pkg/object/webdav.go:1`
— `//go:build !nowebdav`, а `object_storage_test.go:976` вызывает `newWebDAV` без
тега). Production-код (`restful.go` без build-тегов) проверяется сборкой движка с
полным набором тегов. Точными командами — tasks.md.

## Integration Points

- **`s3client` и SDK других бэкендов** получают `httpClient` или его `Transport`
  (список — proposal.md, Impact). Контракт `http.Client`/`http.Transport` не
  меняется; для них обёртка прозрачна до истечения срока.
- **`cmd/format.go:254-279`** читает `GetHttpClient().Transport.(*http.Transport)`
  и правит `TLSClientConfig` — тип транспорта прежний, приведение остаётся
  валидным.
- **`chunk.Config`** (`GetTimeout`, `PutTimeout`, `MaxRetries`,
  pkg/chunk/cached_store.go:662-672) — бюджеты, с которыми связан инвариант I5.
  Для mount и gateway значения задаются флагами `--get-timeout`/`--put-timeout`
  (по умолчанию 60 с, cmd/flags.go:118-126).
- **`pkg/vfs`** — `reader.maxRetries` из `io-retries` (pkg/vfs/reader.go:783,
  cmd/flags.go:127-131), ожидание `fileWriter.flush` (pkg/vfs/writer.go:620-623).
- **`pkg/sync`** — одиночное копирование объекта одним GET + одним PUT
  (`try(3, …)`, pkg/sync/sync.go:1029, :1050); объекты размером от
  `max(2 × MinPartSize, maxBlock)` идут частями multipart (sync.go:1028,
  :1033-1062).
- **`S3Sink`** meta proxy (pkg/meta/s3_sink.go:65-66) — мелкие PUT событий.
- **In-flight `enable-meta-proxy-data-path-compaction`** — добавит прокси data
  path к объектам; унаследует срок жизни соединения без изменений в своём коде.

## Risks / Trade-offs

| Риск | Митигация |
|---|---|
| Одиночный HTTP-запрос длиннее оставшегося срока жизни обрывается и начинается заново. В слое данных недостижимо: запрос ≤ блока и ≤ 60 с против 300 с (I5), повтор `MaxRetries + 1`. Достижимо вне него: `juicefs sync` одиночным копированием (в хранилище без multipart или для объекта меньше `max(2 × MinPartSize, maxBlock)`), стриминг объекта командами `object` | Известное ограничение; follow-up — отдельное решение по `sync` (Open Questions) |
| `--get-timeout`/`--put-timeout` ≥ 5 мин в mount/gateway ломают I5: медленный запрос обрывается каждой попыткой | I5 проверяется тестом для конфигурации по умолчанию; follow-up — предупреждение в `Config.SelfCheck` при таймауте ≥ `object.ConnMaxLifetime` |
| Фоновые лишние попытки: у непрерывно занятого соединения один запрос за 5 минут обрывается; растут `objectReqErrors` и Debug-записи слоя данных | Ожидаемое следствие ротации; семантика метрик не меняется; зафиксировать при разборе инцидентов |
| SDK бэкендов без собственных повторов возвращают ошибку вызывающему коду при обрыве в процессе | То же, что при любом обрыве соединения; политики SDK не меняются |
| Истёкшее свободное соединение держит сокет до следующего использования | Не дольше `IdleConnTimeout` 300 с; потолок — `MaxIdleConnsPerHost` 500 |
| Ленивая проверка не видит истечения заблокированному `Read` | Достаточно: запрос всегда начинается с `Write` (Execution Flow, п. 3) |

**Вызовы вне retry-циклов chunk store** (D7, I7). Источником ретрая данных
является `pkg/chunk` (`MaxRetries`, дефолт 10 — pkg/chunk/cached_store.go:476,
:1011-1012). Вызовы ниже не имеют своего повтора и при обрыве в процессе
получают одну неудачную попытку; она возможна только если запрос выполняется в
момент пересечения соединением границы 5 минут (вероятность ≈ длительность
запроса / 300 с на соединение за срок жизни). Запрос без тела, начатый на уже
истёкшем свободном соединении, транспортом повторяется сам.

| Вызыватель | Операция | Одна неудачная попытка |
|---|---|---|
| запись блока — `cachedStore.upload` (pkg/chunk/cached_store.go:437-493, :495-587) | PUT ≤ блока | не одна: повтор `MaxRetries + 1`, каждая ≤ `PutTimeout` |
| чтение блока — `loadRange`/`load`/`loadCiphertext` (pkg/chunk/cached_store.go:830-881, :883-923, :958-986) | GET ≤ блока | не одна: повтор `sliceReader.run` до `maxRetries` (pkg/vfs/reader.go:236-242) |
| компакция — `vfs.Compact` (pkg/vfs/compact.go:79-107) ← `meta.CompactChunk` (cmd/mount.go:336-343) | GET/PUT блоков | чтение и запись — через строки выше; ошибка компакции возвращается движку метаданных |
| удаление блока — `cachedStore.delete` (pkg/chunk/cached_store.go:417-435) ← `store.Remove` (:263-266, :1376-1379) | DELETE | `meta.DeleteSlice` (cmd/mount.go:333-335; cmd/gc.go:137-140): ошибка возвращается движку метаданных, слайс не удаляется; pkg/vfs/writer.go:348-350 и cmd/reencrypt_worker.go:324-350: ошибка игнорируется, объект остаётся для gc |
| gc объектов (cmd/gc.go:460, :536, :607) | DELETE, LIST, HEAD | Delete — Warn, объект останется до следующего gc; Head — Warn, объект пропускается и не удаляется; List — ошибка возвращается |
| fsck (cmd/fsck.go:200-213) | HEAD | Warn, блок не помечается битым |
| destroy (cmd/destroy.go:191-208) | DELETE | Warn, счётчик failed |
| `juicefs sync` (pkg/sync/sync.go:434, :1029, :1050; List :317, :1819) | DELETE, GET, PUT, LIST | Delete и одиночное копирование — `try(3)`; List — без повтора, листинг прерывается |
| `S3Sink.Publish` (pkg/meta/s3_sink.go:122-143) | PUT события | при включённом spill событие уходит в spill; иначе ошибка возвращается потребителю |
| старт хранилища — `createStorage` (cmd/format.go:240); сетевой вызов только `autoS3Region` для адреса из одного имени бакета (pkg/object/s3.go:417-461) | GetBucketLocation | отказ создания хранилища (`buildCloudDriveStack`, cmd/clouddrive.go:1275-1279) |

Обработка у всех вызывателей консервативная: объект не удаляется, слайс остаётся
pending, событие уходит в spill. Обработка ошибки обработчиком `meta.DeleteSlice`
на стороне движка метаданных в этом change не проверяется и не меняется.

## Migration Plan

Миграции нет: формат объектов, метаданные, флаги и конфигурация не меняются.
Развёртывание — обычная сборка; на стенде сначала движок (теги `cfapionly`), с
замером скорости на длинной сессии (tasks.md, группа 4). Откат — возврат
предыдущего бинарника; персистентного состояния изменение не вводит.

## Open Questions

- Порог стендового гейта: какая доля падения скорости на 6-й и 12-й минуте
  считается рецидивом. В tasks.md стоит предложение архитектора (50 % от первой
  минуты); подтверждает владелец. На код и спеку не влияет.
- Нужен ли Debug-маркер истечения соединения для стендовой диагностики (D10) —
  добавляется отдельным change при необходимости.
- `juicefs sync`: считать ограничение для объектов дольше 5 минут в одиночном
  копировании принятым или делать ranged/multipart-путь — отдельное решение.
- В контексте задачи упомянута capability `clouddrive-hydrate`; в worktree её
  нет (в `openspec/specs/` 10 capability, плоско).
