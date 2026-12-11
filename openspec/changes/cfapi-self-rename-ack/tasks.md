# Tasks — cfapi-self-rename-ack

Вердикт архитектора 11.12 вечер (change №2 из F-08-волны; рекомендация
принята с критерием отката). Гейты — tagged; сьюты cfapi + cfprovider.

## 1. Реализация

- [ ] 1.1 ingest.go (:1399-1442): флаг «без ACK» при срабатывании
      selfRenameSuppressed — defer (:1400-1405) не отправляет AnswerRename;
      Debug-лог ветки сохраняется.
- [ ] 1.2 pkg/cfapi/errorclass.go: класс FilterErrorStaleRequest («stale_request»,
      String()) после NotAPlaceholder; кейс в ClassifyFilterError: errors.As на
      *HRESULTError → код 0x80070057 → StaleRequest, прочие HRESULT → Internal.
- [ ] 1.3 pkg/cfapi/errorclass_test.go: кейсы классификации (0x80070057 → новый
      класс; прочий HRESULT → Internal; ErrorCode через %w-обёртку).

## 2. Тесты (pkg/cfprovider)

- [ ] 2.1 Ветка self-rename: CfExecute/AnswerRename НЕ вызывается (счётчик
      renameAckCount), backend renames == 0, журнал пуст.
- [ ] 2.2 Чужой rename: ACK отправляется как раньше (зеркала :1738/:1778/:1807
      зелёные без правок).
- [ ] 2.3 TestEventsFileRenamedEchoSuppressedInIngest (:2408-2455): ожидание
      renameAckCount 3 → 2; сценарий «Эхо переноса применителя» остаётся
      зелёным.
- [ ] 2.4 DIR_MOVED применителя (applyDirMoved → notifyRenamePaths isDir=true):
      нет Warn 0x80070057, перенос применяется.

## 3. Верификация

- [ ] 3.1 Tagged-гейты: build, vet, сьюты cfapi + cfprovider.
- [ ] 3.2 Стенд P-ACK (после apply, основная сессия): серверный перенос
      каталога — нет Warn «ack rename ... 0x80070057», перенос доносится ≤2с,
      пользовательский rename каталога регрессии не имеет.

## Definition of Done

- Тесты 2.1-2.4 зелёные на tagged-гейтах.
- На стенде P-ACK шум исчез, перенос работает.
- `openspec validate cfapi-self-rename-ack --strict` — без структурных ошибок.

## Известные замечания validate

- WARNING >500-симв — пре-существующий класс SoT (эскалация при архивации).
