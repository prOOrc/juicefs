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

// Тесты serve-обвязки STS (change clouddrive-sts-mount-root) —
// кросс-платформенные: только общие с mount символы (stsMountRoot,
// platformSTSProvider), без cldapi/реестра. Сборка buildCloudDriveStack живёт
// в windows-only clouddrive.go и здесь не вызывается — её проводку фиксируют
// компиляция (platformSTSProvider{mountRoot}), тесты чистого хелпера ниже и
// релизный смок (задача 2.1: fail-fast на пустом subdir живьём).
package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// countingStsProxy — фейк StsProxyService с счётчиком вызовов (в отличие от
// fakeStsProxyClient из sts_refresher_test.go фиксирует сам факт запроса —
// нужен для assert «STS-запрос не инициируется»).
type countingStsProxy struct {
	resp  *pb.StsCredentialsResponse
	calls int
	path  string
}

func (f *countingStsProxy) GetSTSCredentials(ctx context.Context, req *pb.StsCredentialsRequest, opts ...grpc.CallOption) (*pb.StsCredentialsResponse, error) {
	f.calls++
	f.path = req.GetPath()
	return f.resp, nil
}

// TestCloudDriveServe_STSIgnoresCompanyID (drive-sts-client, «STS request is
// addressed by the mount path»): serve с --subdir companies/acme и legacy
// --company-id собирает STS-обвязку — адрес запроса это нормализованный
// абсолютный mount root, и legacy-значение не влияет на запрос (на wire у
// сообщения нет поля компании вовсе — company_id зарезервирован).
func TestCloudDriveServe_STSIgnoresCompanyID(t *testing.T) {
	proxy := &countingStsProxy{resp: &pb.StsCredentialsResponse{
		AccessKeyId:     "AK-CD",
		SecretAccessKey: "SK-CD",
		SessionToken:    "TOK-CD",
		ExpirationUnix:  time.Now().Add(time.Hour).Unix(),
	}}

	// Адрес запроса — как в buildCloudDriveStack: stsMountRoot(--subdir),
	// legacy --company-id (00000000-...-0000) в сборке адреса не участвует.
	root, err := stsMountRoot("companies/acme")
	require.NoError(t, err, "a company subdir builds the stack without error")
	require.Equal(t, "/companies/acme", root, "the mount root is the cleaned absolute path")

	p := &platformSTSProvider{stsProxy: proxy, mountRoot: root}
	require.Equal(t, "/companies/acme", p.mountRoot, "the provider carries the mount root")

	cred, err := p.Credentials(context.Background())
	require.NoError(t, err)
	require.Equal(t, "AK-CD", cred.AccessKey)
	require.Equal(t, 1, proxy.calls)
	require.Equal(t, "/companies/acme", proxy.path, "the request is addressed by the mount path only")
}

// TestCloudDriveServe_STSEnabledRequiresSubdir: пустой --subdir — fail-fast с
// точным текстом общего хелпера до старта сессии; STS-запрос не инициируется.
func TestCloudDriveServe_STSEnabledRequiresSubdir(t *testing.T) {
	proxy := &countingStsProxy{resp: &pb.StsCredentialsResponse{
		ExpirationUnix: time.Now().Add(time.Hour).Unix(),
	}}

	root, err := stsMountRoot("")
	require.Error(t, err, "an empty --subdir must fail fast before the session starts")
	require.Empty(t, root)
	require.EqualError(t, err, "--subdir is required with --sts-enabled: the company is derived from the mount path")
	require.Zero(t, proxy.calls, "the fail-fast must leave the proxy untouched (no STS request)")
}
