package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sociaro-Research/open-media-gateway/internal/apikey"
	"github.com/Sociaro-Research/open-media-gateway/internal/postgres"
	"github.com/Sociaro-Research/open-media-gateway/internal/providerconfig"
	remote "github.com/Sociaro-Research/open-media-gateway/internal/remoteworkspace"
	wa "github.com/Sociaro-Research/open-media-gateway/internal/workspaceauth"
	"github.com/google/uuid"
)

type cancelConfirmationFixture struct {
	remoteFixture
	attempt     remote.Attempt
	cleared     bool
	beforeClear func()
}

func (f *cancelConfirmationFixture) AuthorizationAttempt(context.Context, string) (remote.Attempt, error) {
	return f.attempt, nil
}
func (f *cancelConfirmationFixture) SaveAuthorizationAttempt(_ context.Context, v remote.Attempt) (remote.Attempt, error) {
	f.attempt = v
	return v, nil
}
func (f *cancelConfirmationFixture) ClearAuthorizationAttempt(context.Context, string, string) error {
	if f.beforeClear != nil {
		f.beforeClear()
	}
	f.cleared = true
	return nil
}
func (f *cancelConfirmationFixture) FinishAuthorizationStart(context.Context, string, string, bool) error {
	return nil
}
func TestCancellationKeepsProofUnlessHostConfirms(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		body      string
		confirmed bool
	}{{"ambiguous expired host", 410, `{"error":{"code":"expired"}}`, false}, {"missing confirmation", 200, `{}`, false}, {"false confirmation", 200, `{"cancelled":false}`, false}, {"invalid response", 200, `not JSON`, false}, {"confirmed", 200, `{"cancelled":true}`, true}} {
		t.Run(test.name, func(t *testing.T) {
			host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(test.status); fmt.Fprint(w, test.body) }))
			defer host.Close()
			cipher, _ := providerconfig.NewCipher(strings.Repeat("t", 32))
			encrypted, _ := cipher.Encrypt([]byte("retained-synthetic-device-proof"))
			repo := &cancelConfirmationFixture{attempt: remote.Attempt{ID: "attempt", Owner: "alice", Origin: host.URL, Cipher: encrypted}}
			manager := remote.New(repo, cipher, host.Client())
			err := manager.CancelAuthorization(context.Background(), "alice", "attempt")
			if (err == nil) != test.confirmed || repo.cleared != test.confirmed {
				t.Fatalf("false cancellation success/discard: err=%v cleared=%v", err, repo.cleared)
			}
		})
	}
}
func TestExpiredCancellationRevokesIssuedKeyBeforeClearingProof(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := configuredCentralTestContext(t)
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Owner", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE system_settings SET customer_workspaces=TRUE,shared_resources=TRUE`); e != nil {
		t.Fatal(e)
	}
	repo := postgres.NewSystemRepository(db)
	cipher, _ := providerconfig.NewCipher(strings.Repeat("c", 32))
	authority := wa.New(repo, cipher)
	device, _ := wa.DeviceCode()
	request, e := authority.Start(ctx, device, wa.Challenge{InstallationProof: device, Label: "Synthetic installation", Origin: "http://localhost:8088"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = repo.Approve(ctx, owner.ID, request.Code, wa.Approval{Consent: true}); e != nil {
		t.Fatal(e)
	}
	issued, token, e := authority.Poll(ctx, device)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE workspace_authorizations SET expires_at=NOW()-INTERVAL '1 second' WHERE device_hash=$1`, wa.Digest(device)); e != nil {
		t.Fatal(e)
	}
	if _, _, e = authority.Poll(ctx, device); !errors.Is(e, wa.ErrUnavailable) {
		t.Fatal("expiry allowed new redemption", e)
	}
	if _, e = repo.Approve(ctx, owner.ID, request.Code, wa.Approval{Company: issued.Company, Consent: true}); !errors.Is(e, wa.ErrUnavailable) {
		t.Fatal("expiry allowed consent", e)
	}
	// Start cleanup may erase expired delivery ciphertext, but must retain the
	// proof->issued-key relation needed by later cancellation.
	another, _ := wa.DeviceCode()
	if _, e = authority.Start(ctx, another, wa.Challenge{InstallationProof: device, Label: "Other request", Origin: "http://localhost:8088"}); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE system_settings SET customer_workspaces=FALSE`); e != nil {
		t.Fatal(e)
	}
	keys := postgres.NewAPIKeyRepository(db)
	if _, _, e = keys.Authenticate(ctx, apikey.Hash(token)); e != nil {
		t.Fatal("fixture key was not active before cancellation", e)
	}
	hostServer := &Server{workspaceAuthorization: authority}
	host := httptest.NewTLSServer(http.HandlerFunc(hostServer.cancelWorkspaceAuthorization))
	defer host.Close()
	encrypted, _ := cipher.Encrypt([]byte(device))
	local := &cancelConfirmationFixture{attempt: remote.Attempt{ID: "local-attempt", Owner: "alice", Origin: host.URL, Cipher: encrypted, Expires: time.Now().Add(-time.Minute)}}
	local.beforeClear = func() {
		t.Helper()
		if _, _, err := keys.Authenticate(ctx, apikey.Hash(token)); !errors.Is(err, apikey.ErrNotFound) {
			t.Fatal("local proof cleared while grant still authenticates", err)
		}
	}
	client := remote.New(local, cipher, host.Client())
	if e = client.CancelAuthorization(ctx, "alice", "local-attempt"); e != nil || !local.cleared {
		t.Fatal("expired cancellation not confirmed", e)
	}
	if e = client.CancelAuthorization(ctx, "alice", "local-attempt"); e != nil {
		t.Fatal("repeated cancellation failed", e)
	}
	var state string
	var ciphertext []byte
	if e = db.QueryRow(`SELECT status,token_ciphertext FROM workspace_authorizations WHERE device_hash=$1`, wa.Digest(device)).Scan(&state, &ciphertext); e != nil || state != "cancelled" || len(ciphertext) != 0 {
		t.Fatal("issued proof not tombstoned", state, e)
	}
}
func TestExpiredLocalAttemptCannotLoseRevocationProofOnNewStart(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	calls := 0
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; http.Error(w, "unexpected", 500) }))
	defer host.Close()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("p", 32))
	proof, _ := wa.DeviceCode()
	encrypted, _ := cipher.Encrypt([]byte(proof))
	repo := postgres.NewSystemRepository(db)
	original := remote.Attempt{Owner: owner.ID, ID: uuid.NewString(), Origin: host.URL, Name: "Original", ClientOrigin: "http://localhost:8088", Cipher: encrypted, Version: 0, Expires: time.Now().Add(-time.Minute)}
	if _, e = repo.SaveAuthorizationAttempt(ctx, original); e != nil {
		t.Fatal(e)
	}
	candidate := original
	candidate.ID = uuid.NewString()
	candidate.Cipher = []byte("must-not-replace")
	candidate.Expires = time.Now().Add(time.Minute)
	recovered, e := repo.SaveAuthorizationAttempt(ctx, candidate)
	if e != nil || recovered.ID != original.ID || string(recovered.Cipher) != string(original.Cipher) {
		t.Fatal("expiry discarded old proof", e)
	}
	candidate.Name = "Different request"
	if _, e = repo.SaveAuthorizationAttempt(ctx, candidate); !errors.Is(e, remote.ErrConflict) {
		t.Fatal("new metadata discarded old proof", e)
	}
	manager := remote.New(repo, cipher, host.Client())
	if _, e = manager.BeginAuthorization(ctx, owner.ID, host.URL, original.Name, original.ClientOrigin, 0); !errors.Is(e, wa.ErrUnavailable) || calls != 0 {
		t.Fatal("expired request restarted or proof lost", e, calls)
	}
	kept, e := repo.AuthorizationAttempt(ctx, owner.ID)
	if e != nil || kept.ID != original.ID {
		t.Fatal("pending proof missing", e)
	}
}

func TestFailedNewStartKeepsNoRequestSoRetryWorks(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		var in struct {
			Device string `json:"device_code"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"user_code":%q}`, wa.UserCode(in.Device))
	}))
	defer host.Close()
	down := httptest.NewTLSServer(http.NotFoundHandler())
	downURL, downClient := down.URL, down.Client()
	down.Close()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("r", 32))
	repo := postgres.NewSystemRepository(db)
	manager := remote.New(repo, cipher, host.Client())
	begin := func(m *remote.Manager, origin string) (remote.AuthorizationView, error) {
		return m.BeginAuthorization(ctx, owner.ID, origin, "Local installation", "http://localhost:8088", 0)
	}
	kept := func() (remote.Attempt, bool) {
		attempt, err := repo.AuthorizationAttempt(ctx, owner.ID)
		return attempt, !errors.Is(err, remote.ErrNotFound)
	}
	if _, e = begin(remote.New(repo, cipher, downClient), downURL); !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("unreachable server accepted start", e)
	}
	if _, ok := kept(); ok {
		t.Fatal("unreachable server left a request that blocks the next try")
	}
	if _, e = begin(manager, host.URL); !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("refused start succeeded", e)
	}
	if _, ok := kept(); ok {
		t.Fatal("refused start left a request that blocks the next try")
	}
	status.Store(http.StatusOK)
	view, e := begin(manager, host.URL)
	if e != nil || view.Code == "" {
		t.Fatal("retry after a failed start did not begin at once", e)
	}
	// A request the server already accepted keeps its proof when a later retry fails.
	status.Store(http.StatusBadGateway)
	if _, e = begin(manager, host.URL); !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("failed retry succeeded", e)
	}
	if attempt, ok := kept(); !ok || attempt.ID != view.ID {
		t.Fatal("accepted request lost its proof on a failed retry")
	}
}

func TestFailedCreatorKeepsRequestAConcurrentStartReturned(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	var starts atomic.Int32
	held, release := make(chan struct{}), make(chan struct{})
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/workspace/cancel" {
			fmt.Fprint(w, `{"cancelled":true}`)
			return
		}
		var in struct {
			Device string `json:"device_code"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The first start (the creator) is held, then fails after the second one succeeded.
		if starts.Add(1) == 1 {
			close(held)
			<-release
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprintf(w, `{"user_code":%q}`, wa.UserCode(in.Device))
	}))
	defer host.Close()
	letCreatorFail := sync.OnceFunc(func() { close(release) })
	defer letCreatorFail()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("s", 32))
	repo := postgres.NewSystemRepository(db)
	manager := remote.New(repo, cipher, host.Client())
	begin := func() (remote.AuthorizationView, error) {
		return manager.BeginAuthorization(ctx, owner.ID, host.URL, "Local installation", "http://localhost:8088", 0)
	}
	creator := make(chan error, 1)
	go func() { _, err := begin(); creator <- err }()
	select {
	case <-held:
	case e := <-creator:
		t.Fatal("creator start failed before the host received it", e)
	case <-time.After(30 * time.Second):
		t.Fatal("host never received the creator start")
	}
	view, e := begin()
	if e != nil || view.Code == "" {
		t.Fatal("concurrent start did not reuse the pending request", e)
	}
	letCreatorFail()
	if e = <-creator; !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("held start did not fail", e)
	}
	kept, e := repo.AuthorizationAttempt(ctx, owner.ID)
	if e != nil || kept.ID != view.ID || len(kept.Cipher) == 0 {
		t.Fatal("failed creator dropped the request another start returned", e)
	}
	if resumed, e := manager.Authorization(ctx, owner.ID); e != nil || resumed.ID != view.ID || resumed.Code != view.Code {
		t.Fatal("returned request cannot be resumed", e)
	}
	if e = manager.CancelAuthorization(ctx, owner.ID, view.ID); e != nil {
		t.Fatal("returned request cannot be cancelled", e)
	}
}

// failingLookupRepository fails the read that follows an accepted start, like a
// database error right after the central server said yes.
type failingLookupRepository struct {
	*postgres.SystemRepository
	fail atomic.Bool
}

func (r *failingLookupRepository) AuthorizationAttempt(ctx context.Context, owner string) (remote.Attempt, error) {
	if r.fail.Load() {
		return remote.Attempt{}, errors.New("synthetic database failure")
	}
	return r.SystemRepository.AuthorizationAttempt(ctx, owner)
}

func TestAcceptedStartKeepsRequestWhenReadingItBackFails(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	repo := &failingLookupRepository{SystemRepository: postgres.NewSystemRepository(db)}
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Device string `json:"device_code"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The central server accepts; only the local read after it fails.
		repo.fail.Store(true)
		fmt.Fprintf(w, `{"user_code":%q}`, wa.UserCode(in.Device))
	}))
	defer host.Close()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("a", 32))
	manager := remote.New(repo, cipher, host.Client())
	if _, e = manager.BeginAuthorization(ctx, owner.ID, host.URL, "Local installation", "http://localhost:8088", 0); e == nil {
		t.Fatal("start succeeded although reading the request back failed")
	}
	repo.fail.Store(false)
	kept, e := repo.AuthorizationAttempt(ctx, owner.ID)
	if e != nil || len(kept.Cipher) == 0 {
		t.Fatal("request the central server accepted was dropped", e)
	}
	// The owner can still see the code and finish or cancel it.
	if view, e := manager.Authorization(ctx, owner.ID); e != nil || view.ID != kept.ID || view.Code == "" {
		t.Fatal("accepted request cannot be resumed", e)
	}
}

func TestLegacyIssuedReplyCannotBecomeDedicated(t *testing.T) {
	calls := 0
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/auth/workspace/poll" {
			t.Error("legacy reply caused another outbound operation")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"token":"synthetic-legacy-token","organization_id":"11111111-1111-4111-8111-111111111111","provisioning":"legacy"}`)
	}))
	defer host.Close()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("t", 32))
	encrypted, _ := cipher.Encrypt([]byte("synthetic-device-proof"))
	repo := &cancelConfirmationFixture{attempt: remote.Attempt{ID: "attempt", Owner: "alice", Origin: host.URL, Cipher: encrypted}}
	manager := remote.New(repo, cipher, host.Client())
	if _, err := manager.PollAuthorization(context.Background(), "alice", "attempt"); !errors.Is(err, wa.ErrLegacy) || repo.cleared || calls != 1 {
		t.Fatal("legacy reply relabeled or discarded", err, calls)
	}
}

// The creator fails after the central server answered the reusing start but before
// that start has finished, so nothing has marked the request accepted yet.
func TestFailedCreatorKeepsRequestAReusingStartIsStillFinishing(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	var starts atomic.Int32
	creatorHeld, releaseCreator := make(chan struct{}), make(chan struct{})
	reuserAnswered, finishReuser := make(chan struct{}), make(chan struct{})
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Device string `json:"device_code"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if starts.Add(1) == 1 {
			close(creatorHeld)
			<-releaseCreator
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		// The reply is sent, but the body only ends once the creator has failed.
		fmt.Fprintf(w, `{"user_code":%q}`, wa.UserCode(in.Device))
		w.(http.Flusher).Flush()
		close(reuserAnswered)
		<-finishReuser
	}))
	defer host.Close()
	letCreatorFail, letReuserFinish := sync.OnceFunc(func() { close(releaseCreator) }), sync.OnceFunc(func() { close(finishReuser) })
	defer letReuserFinish()
	defer letCreatorFail()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("s", 32))
	repo := postgres.NewSystemRepository(db)
	manager := remote.New(repo, cipher, host.Client())
	type result struct {
		view remote.AuthorizationView
		err  error
	}
	begin := func(out chan<- result) {
		view, err := manager.BeginAuthorization(ctx, owner.ID, host.URL, "Local installation", "http://localhost:8088", 0)
		out <- result{view, err}
	}
	wait := func(ready <-chan struct{}, what string) {
		select {
		case <-ready:
		case <-time.After(30 * time.Second):
			t.Fatal(what)
		}
	}
	creator, reuser := make(chan result, 1), make(chan result, 1)
	go begin(creator)
	wait(creatorHeld, "host never received the creator start")
	go begin(reuser)
	wait(reuserAnswered, "host never answered the reusing start")
	letCreatorFail()
	if r := <-creator; !errors.Is(r.err, remote.ErrUnavailable) {
		t.Fatal("held creator start did not fail", r.err)
	}
	if _, e = repo.AuthorizationAttempt(ctx, owner.ID); e != nil {
		t.Fatal("failed creator dropped the request another start was still finishing", e)
	}
	letReuserFinish()
	r := <-reuser
	if r.err != nil || r.view.Code == "" {
		t.Fatal("start the central server accepted failed after the creator failed", r.err)
	}
	if resumed, e := manager.Authorization(ctx, owner.ID); e != nil || resumed.ID != r.view.ID || resumed.Code != r.view.Code {
		t.Fatal("returned request cannot be resumed", e)
	}
}

// Two starts of the same request are both refused: the request reused by the
// second start must not stay behind, or Connect becomes Retry request for good.
func TestConcurrentStartsAllRefusedKeepNoRequest(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	var starts atomic.Int32
	var accept atomic.Bool
	held, release := make(chan struct{}), make(chan struct{})
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Device string `json:"device_code"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if accept.Load() {
			fmt.Fprintf(w, `{"user_code":%q}`, wa.UserCode(in.Device))
			return
		}
		// The first start is held after the host received it; both are refused.
		if starts.Add(1) == 1 {
			close(held)
			<-release
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer host.Close()
	letFirstFail := sync.OnceFunc(func() { close(release) })
	defer letFirstFail()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("v", 32))
	repo := postgres.NewSystemRepository(db)
	manager := remote.New(repo, cipher, host.Client())
	begin := func() (remote.AuthorizationView, error) {
		return manager.BeginAuthorization(ctx, owner.ID, host.URL, "Local installation", "http://localhost:8088", 0)
	}
	first := make(chan error, 1)
	go func() { _, err := begin(); first <- err }()
	select {
	case <-held:
	case e := <-first:
		t.Fatal("first start failed before the host received it", e)
	case <-time.After(30 * time.Second):
		t.Fatal("host never received the first start")
	}
	if _, e = begin(); !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("refused second start succeeded", e)
	}
	letFirstFail()
	if e = <-first; !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("refused first start succeeded", e)
	}
	if _, e = repo.AuthorizationAttempt(ctx, owner.ID); !errors.Is(e, remote.ErrNotFound) {
		t.Fatal("request refused by every start is still saved", e)
	}
	accept.Store(true)
	if view, e := begin(); e != nil || view.Code == "" {
		t.Fatal("Connect did not start fresh after every start was refused", e)
	}
}

// A 200 whose body is cut off may still be an accepted start: keep its request.
func TestUnreadableAcceptedStartKeepsRequest(t *testing.T) {
	db := workspaceDatabase(t)
	ctx := context.Background()
	owner, e := postgres.NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@fixture.test", "Local admin", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, owner.ID); e != nil {
		t.Fatal(e)
	}
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/workspace/cancel" {
			fmt.Fprint(w, `{"cancelled":true}`)
			return
		}
		fmt.Fprint(w, `{"user_code":`)
	}))
	defer host.Close()
	cipher, _ := providerconfig.NewCipher(strings.Repeat("u", 32))
	repo := postgres.NewSystemRepository(db)
	manager := remote.New(repo, cipher, host.Client())
	if _, e = manager.BeginAuthorization(ctx, owner.ID, host.URL, "Local installation", "http://localhost:8088", 0); !errors.Is(e, remote.ErrUnavailable) {
		t.Fatal("unreadable reply was taken as a usable start", e)
	}
	kept, e := repo.AuthorizationAttempt(ctx, owner.ID)
	if e != nil || len(kept.Cipher) == 0 {
		t.Fatal("start with a 200 reply dropped its request", e)
	}
	resumed, e := manager.Authorization(ctx, owner.ID)
	if e != nil || resumed.ID != kept.ID || resumed.Code == "" {
		t.Fatal("kept request cannot be resumed", e)
	}
	if e = manager.CancelAuthorization(ctx, owner.ID, kept.ID); e != nil {
		t.Fatal("kept request cannot be cancelled", e)
	}
	if _, e = repo.AuthorizationAttempt(ctx, owner.ID); !errors.Is(e, remote.ErrNotFound) {
		t.Fatal("cancelled request is still saved", e)
	}
}
