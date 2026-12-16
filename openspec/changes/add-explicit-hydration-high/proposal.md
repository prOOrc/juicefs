# add-explicit-hydration-high

## Why
«Скачать сейчас» (change аппа add-download-now) гидрирует файл не в процессе serve, а из
процесса приложения: оно вызывает CfHydratePlaceholder блоками не длиннее 8 МиБ. Такие
FETCH-колбэки приходят с флагом CallbackFetchDataFlagExplicitHydration
(E:\pkg\cfapi\consts.go:66), который уже копируется в job.Flags
(E:\pkg\cfapi\callbacks.go:66-96), но classifyFetch
(E:\pkg\cfprovider\fetch_lanes.go:117-128) его не читает. В проде ветка
`!selfInitiated → HIGH` (fetch_lanes.go:119-120) мёртвая: все колбэки несут ключ
единственного соединения провайдера (explorer 16.12), поэтому HIGH для блоков
приложения сегодня — побочный эффект правила длины, а не явный контракт движок↔апп.
Безусловное повышение по флагу отклонено архитектором: store.Hydrate движка
(hydration.go:135-151, :295-322) вызывает тот же CfHydratePlaceholder, и его
гигантские диапазоны перестали бы уступать интерактивным чтениям.

## What Changes
- classifyFetch: задание с флагом ExplicitHydration и длиной не больше HighLenMax
  относится к HIGH независимо от инициатора (правило после hintedHigh и !selfInitiated,
  до правила длины).
- Задания с флагом ExplicitHydration длиннее HighLenMax полосу по флагу не меняют.
- Feeder (fetch.go:256) передаёт признак флага из job.Flags в classifyFetch.
- Тесты классификации в новом файле.

## Capabilities
### New Capabilities
Нет.
### Modified Capabilities
- `fetch-priority-lanes` (change add-fetch-priority-lanes, ещё не заархивирован):
  добавлено требование к классификации явной гидрации (ADDED в его spec).

## Non-goals (запреты исполнителю)
- НЕ повышать до HIGH явную гидрацию длиннее HighLenMax.
- НЕ менять политику воркеров, резерва и уступки LOW→HIGH.
- НЕ менять readFetchPortioned, RESTART_HYDRATION, widening, HighLenMax.
- НЕ добавлять реестр подсказок hintedHigh.
- НЕ менять argv `clouddrive serve` и формат маркеров [progress].
- НЕ редактировать существующие тесты.

## Impact
- Код: E:\pkg\cfprovider\fetch_lanes.go (classifyFetch, сигнатура + правило);
  E:\pkg\cfprovider\fetch.go:256 (feeder: передать explicitHydration);
  опционально отладочная строка FETCH_JOB в E:\pkg\cfprovider\fetch_diagnostics.go:161.
- Тесты: новый E:\pkg\cfprovider\fetch_lanes_explicit_test.go.
- Поведение на текущих входах не меняется (флага explicit в проде от движковых
  гидраций не бывает внутри HIGH-гигантов в HIGH не переводим); изменение закрепляет
  контракт движок↔апп тестами.
