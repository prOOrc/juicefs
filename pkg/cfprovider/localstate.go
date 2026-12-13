/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Локальное состояние записи sync root (add-cfapi-events-consumer,
// design.md D3, задача 4.1): вынесенная из checkFreshness оценка — вердикт
// сравнения версии и локальное состояние записи (identity own/plain/foreign,
// pin, in-sync) — общий код walk-сверки свежести и применителя событий.
// Поведение walk не меняется: checkFreshness воспроизводит прежние
// лог-строки, счётчики и прежний порядок запросов ДОСЛОВНО; при равных
// версиях STANDARD-запроса по-прежнему нет (идемпотентность тёплого
// рестарта), при разошедшихся — ровно один (прежде — inline-проверка в
// checkFreshness, сейчас — localPlaceholderState).
package cfprovider

import (
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// localPlaceholderState — локальное состояние записи sync root: результат
// ОДНОГО STANDARD-запроса (прежде — inline-проверка checkFreshness
// «serr/isPh/info», design.md D3 «вынесенная существующая проверка
// pinned/out-of-sync») плюс классификация идентичности тем же ответом.
// err — ошибка запроса (identity тогда identityUnknown, консервативный
// «состояние недоказано»); pinned/inSync значимы только при own/foreign
// (плейсхолдер с доказанным ответом).
type localPlaceholderState struct {
	identity identityKind
	pinned   bool
	inSync   bool
	// modified — CF_PLACEHOLDER_STANDARD_INFO.ModifiedDataSize того же
	// ответа (носитель подозрения «нетрекнутая локальная правка», change
	// cfapi-offline-edit-startup-reconcile): значим только при
	// доказанном own/in-sync, как pin/in-sync.
	modified int64
	err      error
}

// localPlaceholderState — состояние записи localPath: один
// store.StandardInfoOf (гейты pin/in-sync прежней проверки checkFreshness)
// и классификация идентичности ТЕМ ЖЕ ответом (второго STANDARD-запроса
// нет — прежний walk делал ровно один; равно как и ноль при равных
// версиях — сравнение версии идёт до этого метода).
func (p *Provider) localPlaceholderState(localPath string, inode uint64) localPlaceholderState {
	info, isPh, err := p.store.StandardInfoOf(localPath)
	kind, _, _ := classifyIdentityInfo(info, isPh, err, inode)
	st := localPlaceholderState{
		identity: kind,
		err:      err,
	}
	if err != nil || !isPh || info == nil {
		return st // ответа нет — pin/in-sync недоказаны
	}
	st.pinned = info.PinState == cfapi.PinStatePinned
	st.inSync = info.InSyncState == cfapi.InSyncStateInSync
	st.modified = info.ModifiedDataSize
	return st
}

// freshAssess — исход оценки assessFreshness: вердикт сравнения версии
// (freshness.go compareVersion) и локальное состояние записи для выбора
// действия — identity (own/plain/foreign/unknown), pin и in-sync.
// size/mtime — локальные StatOf-значения вердикта (mtime нужен имени
// конфликтной копии правленной записи — design.md D2). stateErr —
// ошибка STANDARD-запроса (identity == identityUnknown); она НЕ уходит в
// error-возврат (тот — только ошибка StatOf, прежний fc.statErr), чтобы
// вызывающий различал «запись не статится» и «состояние недоказано».
type freshAssess struct {
	verdict  freshVerdict
	isDir    bool
	size     int64
	mtime    time.Time
	identity identityKind
	pinned   bool
	inSync   bool
	// modifiedDataSize — носитель подозрения «нетрекнутая локальная правка»
	// (change cfapi-offline-edit-startup-reconcile): ModifiedDataSize из
	// ТОГО ЖЕ STANDARD-ответа, что identity/pin/in-sync (дополнительного
	// I/O нет); значим только при вердиктах STANDARD-ветки (при equal
	// STANDARD-запроса нет — идемпотентность тёплого рестарта).
	modifiedDataSize int64
	stateErr         error
}

// assessFreshness — оценка записи перед выбором действия (design.md D3:
// checkFreshness делится на оценку и выбор действия): StatOf →
// compareVersion (вердикт); каталоги и stat-ошибки — без вердикта; при
// разошедшейся версии — ОДИН STANDARD-запрос локального состояния
// (localPlaceholderState: identity, pin, in-sync). При равных версиях
// STANDARD-запроса нет — прежняя идемпотентность тёплого рестарта.
// Ошибка StatOf — (freshAssess{}, err); решение (действия вердикта,
// счётчики, лог-строки) остаётся у вызывающего — checkFreshness для walk,
// применитель событий для FILE_WRITTEN.
func (p *Provider) assessFreshness(e BackendEntry, rel, localPath string) (freshAssess, error) {
	var a freshAssess
	size, mtime, isDir, err := p.store.StatOf(localPath)
	if err != nil {
		return a, err
	}
	if isDir {
		a.isDir = true
		return a, nil
	}
	a.size = size
	a.mtime = mtime
	a.verdict = compareVersion(size, mtime, e)
	if a.verdict == freshEqual {
		return a, nil
	}
	st := p.localPlaceholderState(localPath, e.Inode)
	a.identity = st.identity
	a.pinned = st.pinned
	a.inSync = st.inSync
	a.modifiedDataSize = st.modified
	a.stateErr = st.err
	return a, nil
}
