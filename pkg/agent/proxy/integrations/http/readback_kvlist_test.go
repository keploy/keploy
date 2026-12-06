package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

func kvDataPath(sa, key string) string {
	return "/v1/secret/data/keploy/personal-access-tokens/_user/keploy.io/" + sa + "/" + key
}

func kvMetaPath(sa, key string) string {
	return "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/" + sa + "/" + key
}

func kvListPath(sa string) string {
	return "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/" + sa + "?list=true"
}

func kvListAnswer(keys string) string {
	return `{"request_id":"3813b8a7-fe8d-1e00-2e6d-2ee89c15ba14","data":{"keys":[` + keys + `]}}`
}

// TestReadBackAnswersKVListWithWhatTheTestPut verifies that a Vault/OpenBao
// KV v2 metadata LIST GET reads back child keys written by earlier PUT calls
// under the same live directory, rewriting body.data.keys[i] to the live keys.
func TestReadBackAnswersKVListWithWhatTheTestPut(t *testing.T) {
	const (
		recKey1  = "11111111-1111-4111-8111-111111111111"
		liveKey1 = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		recKey2  = "22222222-2222-4222-8222-222222222222"
		liveKey2 = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)
	for _, proven := range []string{"1", "0"} {
		t.Run("proven="+proven, func(t *testing.T) {
			mocks := []*models.Mock{
				learnRecorded("mock-0", 1100*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey1), kpPut(recKey1, kpRecBy, kpRecNano), kpVault, `{"data":{"version":1}}`),
				learnRecorded("mock-1", 1200*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey2), kpPut(recKey2, kpRecBy, kpRecNano), kpVault, `{"data":{"version":1}}`),
				learnRecorded("mock-2", 1300*time.Millisecond, "GET", kvListPath(kpRecBy), "", kpVault, kvListAnswer(`"`+recKey1+`","`+recKey2+`"`)),
			}
			db, served := kpRun(t, proven, mocks, []*req{
				live("PUT", kvDataPath(kpLiveBy, liveKey1), kpPut(liveKey1, kpLiveBy, kpLiveNano), kpVault),
				live("PUT", kvDataPath(kpLiveBy, liveKey2), kpPut(liveKey2, kpLiveBy, kpLiveNano), kpVault),
				live("GET", kvListPath(kpLiveBy), "", kpVault),
			})
			want := kvListAnswer(`"` + liveKey1 + `","` + liveKey2 + `"`)
			if got := served[2].Spec.HTTPResp.Body; got != want {
				t.Fatalf("KV LIST answered\n%s\nwant\n%s", got, want)
			}
			vars := db.consumed[2].Spec.Learned()
			if len(vars) == 0 {
				t.Fatal("expected learned variables on KV LIST mock, got none")
			}
		})
	}
}

// TestKVListReadBackFailClosed exercises the KV v2 LIST matching guards:
// DELETE clears a key, 4xx PUT is ignored, directory-level mutation clears all
// keys, mismatched live directory does not link, and non-list GETs are ignored.
func TestKVListReadBackFailClosed(t *testing.T) {
	const (
		recKey  = "11111111-1111-4111-8111-111111111111"
		liveKey = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	)

	listMock := learnRecorded("mock-list", 1500*time.Millisecond, "GET", kvListPath(kpRecBy), "", kpVault, kvListAnswer(`"`+recKey+`"`))
	putMock := learnRecorded("mock-put", 1100*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey), kpPut(recKey, kpRecBy, kpRecNano), kpVault, `{"data":{"version":1}}`)
	delMock := learnRecorded("mock-del", 1200*time.Millisecond, "DELETE", kvMetaPath(kpRecBy, recKey), "", kpVault, `{}`)
	put404 := learnRecorded("mock-put404", 1250*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey), kpPut(recKey, kpRecBy, kpRecNano), kpVault, `{"errors":["bad"]}`)
	put404.Spec.HTTPResp.StatusCode = 400
	dirDel := learnRecorded("mock-dirdel", 1300*time.Millisecond, "DELETE", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+kpRecBy, "", kpVault, `{}`)

	liveListShape := learn.Shape{
		Leaves: map[string]learn.Leaf{
			"url.path.0": {Path: "url.path.0", Value: "v1"},
			"url.path.1": {Path: "url.path.1", Value: "secret"},
			"url.path.2": {Path: "url.path.2", Value: "metadata"},
			"url.path.3": {Path: "url.path.3", Value: "keploy"},
			"url.path.4": {Path: "url.path.4", Value: "personal-access-tokens"},
			"url.path.5": {Path: "url.path.5", Value: "_user"},
			"url.path.6": {Path: "url.path.6", Value: "keploy.io"},
			"url.path.7": {Path: "url.path.7", Value: kpLiveBy},
		},
	}
	mkEarlier := func(mockName, sa, key string) learn.Earlier {
		return learn.Earlier{
			Mock: mockName,
			Seen: []learn.Seen{
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.0"}, Live: "v1"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.1"}, Live: "secret"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.2"}, Live: "data"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.3"}, Live: "keploy"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.4"}, Live: "personal-access-tokens"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.5"}, Live: "_user"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.6"}, Live: "keploy.io"},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.7"}, Live: sa},
				{Side: learn.Request, Leaf: learn.Leaf{Path: "url.path.8"}, Live: key},
			},
		}
	}

	t.Run("non-list GET is rejected by putFollows", func(t *testing.T) {
		plain := learnRecorded("m", 100*time.Millisecond, "GET", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/"+kpRecBy, "", kpVault, `{}`)
		if putFollows(plain, putMock) {
			t.Fatal("GET without ?list=true followed child data PUT as KV LIST")
		}
		extra := learnRecorded("m2", 100*time.Millisecond, "GET", kvListPath(kpRecBy)+"&extra=1", "", kpVault, `{}`)
		if putFollows(extra, putMock) {
			t.Fatal("GET with extra query param followed child data PUT as KV LIST")
		}
		noMeta := learnRecorded("m3", 100*time.Millisecond, "GET", "/v1/secret/data/keploy/dir?list=true", "", kpVault, `{}`)
		noMetaChild := learnRecorded("m3-child", 50*time.Millisecond, "PUT", "/v1/secret/data/keploy/dir/"+recKey, "{}", kpVault, `{}`)
		if putFollows(noMeta, noMetaChild) {
			t.Fatal("GET without metadata segment followed child data PUT as KV LIST")
		}
	})

	t.Run("DELETE child metadata clears written key", func(t *testing.T) {
		a, ok := putAccess(listMock, []*models.Mock{putMock, delMock}, []learn.Earlier{mkEarlier("mock-put", kpLiveBy, liveKey)}, liveListShape)
		if !ok {
			t.Fatal("putAccess returned ok=false")
		}
		if len(a.Read) != 0 || storedAny(a.Written) {
			t.Fatalf("expected deleted child key to be cleared, got Written=%+v Read=%+v", a.Written, a.Read)
		}
	})

	t.Run("4xx PUT is ignored and leaves earlier 2xx PUT intact", func(t *testing.T) {
		a, ok := putAccess(listMock, []*models.Mock{putMock, put404}, []learn.Earlier{mkEarlier("mock-put", kpLiveBy, liveKey), mkEarlier("mock-put404", kpLiveBy, liveKey)}, liveListShape)
		if !ok {
			t.Fatal("putAccess returned ok=false")
		}
		if len(a.Written[0]) == 0 || len(a.Written[1]) != 0 || len(a.Read) == 0 {
			t.Fatalf("expected 4xx PUT ignored while 2xx PUT stays written, got Written=%+v Read=%+v", a.Written, a.Read)
		}
	})

	t.Run("directory-level non-read call clears tracked keys", func(t *testing.T) {
		a, ok := putAccess(listMock, []*models.Mock{putMock, dirDel}, []learn.Earlier{mkEarlier("mock-put", kpLiveBy, liveKey)}, liveListShape)
		if !ok {
			t.Fatal("putAccess returned ok=false")
		}
		if storedAny(a.Written) || len(a.Read) != 0 {
			t.Fatalf("expected directory DELETE to clear tracked keys, got Written=%+v Read=%+v", a.Written, a.Read)
		}
	})

	t.Run("different live directory does not link", func(t *testing.T) {
		a, ok := putAccess(listMock, []*models.Mock{putMock}, []learn.Earlier{mkEarlier("mock-put", "other-sa-id", liveKey)}, liveListShape)
		if !ok {
			t.Fatal("putAccess returned ok=false")
		}
		if storedAny(a.Written) || len(a.Read) != 0 {
			t.Fatalf("expected mismatched live directory to not link, got Written=%+v Read=%+v", a.Written, a.Read)
		}
	})

	t.Run("putFollows and hasMatchingPut", func(t *testing.T) {
		if !putFollows(listMock, putMock) {
			t.Fatal("putFollows returned false for child data PUT")
		}
		if !putFollows(listMock, delMock) {
			t.Fatal("putFollows returned false for child metadata DELETE")
		}
		if !putFollows(listMock, dirDel) {
			t.Fatal("putFollows returned false for directory-level DELETE")
		}
		otherDirDel := learnRecorded("mock-otherdirdel", 1300*time.Millisecond, "DELETE", "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/other-sa", "", kpVault, `{}`)
		if putFollows(listMock, otherDirDel) {
			t.Fatal("putFollows returned true for sibling directory DELETE")
		}
		otherPut := learnRecorded("mock-other", 1100*time.Millisecond, "PUT", kvDataPath("other-sa", recKey), "{}", kpVault, `{}`)
		if putFollows(listMock, otherPut) {
			t.Fatal("putFollows returned true for sibling directory PUT")
		}
		tr := learn.NewTracker()
		tr.Begin()
		tr.ServedMock(otherPut)
		if hasMatchingPut(tr, listMock) {
			t.Fatal("hasMatchingPut returned true for unrelated directory PUT")
		}
		metaPut := learnRecorded("mock-metaput", 1150*time.Millisecond, "PUT", kvMetaPath(kpRecBy, recKey), "{}", kpVault, `{}`)
		tr.ServedMock(metaPut)
		if hasMatchingPut(tr, listMock) {
			t.Fatal("hasMatchingPut returned true for non-data metadata PUT")
		}
		tr.ServedMock(putMock)
		if !hasMatchingPut(tr, listMock) {
			t.Fatal("hasMatchingPut returned false for matching child data PUT")
		}
	})

	t.Run("child PUT on another host does not leak into LIST readback", func(t *testing.T) {
		otherHostHdr := map[string]string{"Host": "other-vault.test:8200", "X-Vault-Request": "true"}
		otherHostPut := learnRecorded("mock-other-host-put", 1100*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey), kpPut(recKey, kpRecBy, kpRecNano), otherHostHdr, `{"data":{"version":1}}`)
		if putFollows(listMock, otherHostPut) {
			t.Fatal("putFollows returned true for child PUT on another host")
		}
		a, ok := putAccess(listMock, []*models.Mock{otherHostPut}, []learn.Earlier{mkEarlier("mock-other-host-put", kpLiveBy, liveKey)}, liveListShape)
		if !ok {
			t.Fatal("putAccess returned ok=false")
		}
		if storedAny(a.Written) || len(a.Read) != 0 {
			t.Fatalf("expected child PUT on another host to not link, got Written=%+v Read=%+v", a.Written, a.Read)
		}
		for _, proven := range []string{"1", "0"} {
			t.Run("proven="+proven, func(t *testing.T) {
				mocks := []*models.Mock{
					learnRecorded("mock-0", 1100*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey), kpPut(recKey, kpRecBy, kpRecNano), otherHostHdr, `{"data":{"version":1}}`),
					learnRecorded("mock-1", 1300*time.Millisecond, "GET", kvListPath(kpRecBy), "", kpVault, kvListAnswer(`"`+recKey+`"`)),
				}
				_, served := kpRun(t, proven, mocks, []*req{
					live("PUT", kvDataPath(kpLiveBy, liveKey), kpPut(liveKey, kpLiveBy, kpLiveNano), otherHostHdr),
					live("GET", kvListPath(kpLiveBy), "", kpVault),
				})
				want := kvListAnswer(`"` + recKey + `"`)
				if got := served[1].Spec.HTTPResp.Body; got != want {
					t.Fatalf("KV LIST leaked child PUT from another host:\ngot  %s\nwant %s", got, want)
				}
			})
		}
	})

	t.Run("end-to-end directory DELETE prevents readback of earlier child PUT", func(t *testing.T) {
		dirPath := func(sa string) string {
			return "/v1/secret/metadata/keploy/personal-access-tokens/_user/keploy.io/" + sa
		}
		for _, proven := range []string{"1", "0"} {
			t.Run("proven="+proven, func(t *testing.T) {
				mocks := []*models.Mock{
					learnRecorded("mock-0", 1100*time.Millisecond, "PUT", kvDataPath(kpRecBy, recKey), kpPut(recKey, kpRecBy, kpRecNano), kpVault, `{"data":{"version":1}}`),
					learnRecorded("mock-1", 1200*time.Millisecond, "DELETE", dirPath(kpRecBy), "", kpVault, `{}`),
					learnRecorded("mock-2", 1300*time.Millisecond, "GET", kvListPath(kpRecBy), "", kpVault, kvListAnswer(`"`+recKey+`"`)),
				}
				_, served := kpRun(t, proven, mocks, []*req{
					live("PUT", kvDataPath(kpLiveBy, liveKey), kpPut(liveKey, kpLiveBy, kpLiveNano), kpVault),
					live("DELETE", dirPath(kpLiveBy), "", kpVault),
					live("GET", kvListPath(kpLiveBy), "", kpVault),
				})
				want := kvListAnswer(`"` + recKey + `"`)
				if got := served[2].Spec.HTTPResp.Body; got != want {
					t.Fatalf("KV LIST after directory DELETE answered\n%s\nwant unmodified recorded answer\n%s", got, want)
				}
			})
		}
	})
}
