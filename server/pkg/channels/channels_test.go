package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func setupChannelsFixture(t *testing.T) (*channels.Store, *access.Store, string, string, string, string, string, string) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name, avatar_url)
		VALUES ($1, $5, 'alice@example.com', 'hash', 'member', 'Alice', 'https://cdn.example.com/alice.png'),
		       ($2, $5, 'bob@example.com', 'hash', 'member', 'Bob', NULL),
		       ($3, $5, 'carol@example.com', 'hash', 'member', 'Carol', NULL),
		       ($4, $5, 'admin@example.com', 'hash', 'admin', 'Admin', NULL)`,
		aliceID, bobID, carolID, adminID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, carolID)

	return channels.NewStore(pool), access.NewStore(pool), orgID, aliceID, bobID, carolID, adminID, teamID
}

func TestChannelCRUDVisibilityAndAccess(t *testing.T) {
	store, _, orgID, aliceID, bobID, carolID, adminID, teamID := setupChannelsFixture(t)
	ctx := context.Background()

	// 1. Private unshared channel: visible only to owner (not bob, not admin).
	priv, err := store.Create(ctx, orgID, aliceID, "notes", "Private scratchpad", nil)
	if err != nil {
		t.Fatalf("Create private channel: %v", err)
	}
	if priv.Visibility != "private" || priv.AccessLevel != "owner" || priv.MemberCount != 1 {
		t.Fatalf("unexpected private summary: %+v", priv)
	}

	if ok, err := store.CanAccess(ctx, orgID, aliceID, false, priv.ID); err != nil || !ok {
		t.Fatalf("owner CanAccess(priv) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.CanAccess(ctx, orgID, bobID, false, priv.ID); err != nil || ok {
		t.Fatalf("bob CanAccess(priv) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := store.CanAccess(ctx, orgID, adminID, true, priv.ID); err != nil || ok {
		t.Fatalf("admin CanAccess(priv) = (%v, %v), want (false, nil)", ok, err)
	}
	authUsers, err := store.AuthorizedUserIDs(ctx, orgID, priv.ID)
	if err != nil || len(authUsers) != 1 || authUsers[0] != aliceID {
		t.Fatalf("AuthorizedUserIDs(priv) = (%v, %v), want [%s]", authUsers, err, aliceID)
	}

	// Duplicate case-insensitive name rejected.
	if _, err := store.Create(ctx, orgID, aliceID, "NOTES", "", nil); err == nil {
		t.Fatalf("expected conflict on duplicate channel name")
	}

	// 2. Shared channel: bob=read, Engineering(carol)=edit.
	shared, err := store.Create(ctx, orgID, aliceID, "engineering", "Eng room", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create shared channel: %v", err)
	}
	if shared.Visibility != "shared" || shared.MemberCount != 3 {
		t.Fatalf("unexpected shared summary: %+v", shared)
	}

	// Bob sees read, Carol sees edit, Admin sees edit (shared channel).
	bobView, err := store.GetForUser(ctx, orgID, bobID, false, shared.ID)
	if err != nil || bobView.AccessLevel != "read" {
		t.Fatalf("bob GetForUser = (%+v, %v), want read", bobView, err)
	}
	carolView, err := store.GetForUser(ctx, orgID, carolID, false, shared.ID)
	if err != nil || carolView.AccessLevel != "edit" {
		t.Fatalf("carol GetForUser = (%+v, %v), want edit", carolView, err)
	}
	adminView, err := store.GetForUser(ctx, orgID, adminID, true, shared.ID)
	if err != nil || adminView.AccessLevel != "edit" {
		t.Fatalf("admin GetForUser = (%+v, %v), want edit", adminView, err)
	}

	// AuthorizedUserIDs includes owner + bob + carol + admin.
	sharedUsers, err := store.AuthorizedUserIDs(ctx, orgID, shared.ID)
	if err != nil || len(sharedUsers) != 4 {
		t.Fatalf("AuthorizedUserIDs(shared) = (%v, %v), want 4 users", sharedUsers, err)
	}

	// 3. Org-wide channel.
	general, err := store.Create(ctx, orgID, aliceID, "general", "Company wide", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create org channel: %v", err)
	}
	if general.Visibility != "org" || general.MemberCount != 4 {
		t.Fatalf("unexpected org summary: %+v", general)
	}

	// ListForUser returns channels sorted by name for Alice (engineering, general, notes).
	aliceList, err := store.ListForUser(ctx, orgID, aliceID, false)
	if err != nil || len(aliceList) != 3 {
		t.Fatalf("alice ListForUser = (%d, %v), want 3", len(aliceList), err)
	}
	if aliceList[0].Name != "engineering" || aliceList[1].Name != "general" || aliceList[2].Name != "notes" {
		t.Fatalf("unexpected channel order: %s, %s, %s", aliceList[0].Name, aliceList[1].Name, aliceList[2].Name)
	}

	// Update: bob (read) forbidden; carol (edit) can update topic but not archive; owner can archive.
	newTopic := "Updated topic"
	if _, err := store.Update(ctx, orgID, bobID, false, shared.ID, channels.UpdatePatch{Topic: &newTopic}); err == nil {
		t.Fatalf("expected bob update to fail with forbidden")
	}
	updated, err := store.Update(ctx, orgID, carolID, false, shared.ID, channels.UpdatePatch{Topic: &newTopic})
	if err != nil || updated.Topic != newTopic {
		t.Fatalf("carol update topic = (%+v, %v)", updated, err)
	}
	archiveTrue := true
	if _, err := store.Update(ctx, orgID, carolID, false, shared.ID, channels.UpdatePatch{Archived: &archiveTrue}); err == nil {
		t.Fatalf("expected non-owner archive to fail")
	}
	archived, err := store.Update(ctx, orgID, aliceID, false, shared.ID, channels.UpdatePatch{Archived: &archiveTrue})
	if err != nil || !archived.Archived {
		t.Fatalf("owner archive = (%+v, %v)", archived, err)
	}
	// Archived channel disappears from ListForUser.
	aliceListAfterArchive, err := store.ListForUser(ctx, orgID, aliceID, false)
	if err != nil || len(aliceListAfterArchive) != 2 {
		t.Fatalf("expected 2 active channels after archive, got %d (%v)", len(aliceListAfterArchive), err)
	}

	// Delete: carol forbidden; owner succeeds; deleted channel name can be reused.
	if err := store.Delete(ctx, orgID, carolID, false, shared.ID); err == nil {
		t.Fatalf("expected carol delete to fail")
	}
	if err := store.Delete(ctx, orgID, aliceID, false, shared.ID); err != nil {
		t.Fatalf("owner delete: %v", err)
	}
	if _, err := store.GetForUser(ctx, orgID, aliceID, false, shared.ID); err == nil {
		t.Fatalf("expected deleted channel to return not found")
	}
	if _, err := store.Create(ctx, orgID, aliceID, "engineering", "Recreated", nil); err != nil {
		t.Fatalf("expected deleted channel name to be reusable: %v", err)
	}
}

func TestChannelMessagesIdempotencyPaginationAndReadMarkers(t *testing.T) {
	store, _, orgID, aliceID, bobID, carolID, _, teamID := setupChannelsFixture(t)
	ctx := context.Background()

	ch, err := store.Create(ctx, orgID, aliceID, "release", "Release coordination", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// Read-only member Bob cannot post.
	if _, _, err := store.PostMessage(ctx, orgID, bobID, false, ch.ID, "hello?", "", "", nil); err == nil {
		t.Fatalf("expected read-only member Bob to be forbidden from posting")
	}

	// Owner Alice posts message 1 with idempotency key.
	m1, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "First message", "client-1", "", nil)
	if err != nil || !created || m1.Seq != 1 || m1.AuthorLabel != "Alice" {
		t.Fatalf("PostMessage 1 = (%+v, created=%v, err=%v)", m1, created, err)
	}
	// Replay with same client_msg_id returns existing message with created=false.
	m1Replay, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "First message", "client-1", "", nil)
	if err != nil || created || m1Replay.ID != m1.ID || m1Replay.Seq != 1 {
		t.Fatalf("PostMessage 1 replay = (%+v, created=%v, err=%v)", m1Replay, created, err)
	}

	// Carol (edit via team) posts messages 2 and 3.
	m2, created, err := store.PostMessage(ctx, orgID, carolID, false, ch.ID, "Second message", "client-2", "", nil)
	if err != nil || !created || m2.Seq != 2 {
		t.Fatalf("PostMessage 2 = (%+v, created=%v, err=%v)", m2, created, err)
	}
	m3, created, err := store.PostMessage(ctx, orgID, carolID, false, ch.ID, "Third message", "", "", nil)
	if err != nil || !created || m3.Seq != 3 {
		t.Fatalf("PostMessage 3 = (%+v, created=%v, err=%v)", m3, created, err)
	}

	// Unread counts: Carol's marker advanced to 3 (0 unread); Alice at 1 (2 unread); Bob at 0 (3 unread).
	carolCh, err := store.GetForUser(ctx, orgID, carolID, false, ch.ID)
	if err != nil || carolCh.UnreadCount != 0 || carolCh.LastSeq != 3 || carolCh.LastMessageAt == nil {
		t.Fatalf("carol summary = (%+v, %v)", carolCh, err)
	}
	aliceCh, err := store.GetForUser(ctx, orgID, aliceID, false, ch.ID)
	if err != nil || aliceCh.UnreadCount != 2 {
		t.Fatalf("alice summary unread = %d, want 2 (err=%v)", aliceCh.UnreadCount, err)
	}
	bobCh, err := store.GetForUser(ctx, orgID, bobID, false, ch.ID)
	if err != nil || bobCh.UnreadCount != 3 {
		t.Fatalf("bob summary unread = %d, want 3 (err=%v)", bobCh.UnreadCount, err)
	}

	// MarkRead is monotonic: advancing Bob to 2, then trying to regress to 1 keeps it at 2.
	if err := store.MarkRead(ctx, orgID, bobID, false, ch.ID, 2); err != nil {
		t.Fatalf("MarkRead(2): %v", err)
	}
	if err := store.MarkRead(ctx, orgID, bobID, false, ch.ID, 1); err != nil {
		t.Fatalf("MarkRead(1): %v", err)
	}
	bobCh, err = store.GetForUser(ctx, orgID, bobID, false, ch.ID)
	if err != nil || bobCh.UnreadCount != 1 {
		t.Fatalf("bob unread after monotonic mark = %d, want 1 (err=%v)", bobCh.UnreadCount, err)
	}

	// Pagination: limit=2 returns [seq 2, seq 3] with hasMore=true, lastSeq=3.
	page1, hasMore, lastSeq, err := store.ListMessages(ctx, orgID, bobID, false, ch.ID, 0, 2)
	if err != nil || !hasMore || lastSeq != 3 || len(page1) != 2 {
		t.Fatalf("ListMessages page1 = (len=%d, hasMore=%v, lastSeq=%d, err=%v)", len(page1), hasMore, lastSeq, err)
	}
	if page1[0].Seq != 2 || page1[1].Seq != 3 {
		t.Fatalf("page1 seqs = [%d, %d], want [2, 3]", page1[0].Seq, page1[1].Seq)
	}

	// Older page: beforeSeq=2 returns [seq 1] with hasMore=false.
	page2, hasMore, lastSeq, err := store.ListMessages(ctx, orgID, bobID, false, ch.ID, 2, 2)
	if err != nil || hasMore || lastSeq != 3 || len(page2) != 1 || page2[0].Seq != 1 {
		t.Fatalf("ListMessages page2 = (%+v, hasMore=%v, lastSeq=%d, err=%v)", page2, hasMore, lastSeq, err)
	}
}

func TestChannelHTTPHandler(t *testing.T) {
	store, _, orgID, aliceID, bobID, _, _, _ := setupChannelsFixture(t)

	var caller channels.Caller
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	caller = channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}

	// POST /api/v1/channels
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/api/v1/channels",
		bytes.NewBufferString(`{"name":"general","topic":"Org announcements","access":[{"subject_kind":"org","level":"read"}]}`)))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/channels status = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	var created channels.ChannelSummary
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created channel: %v", err)
	}
	if created.Name != "general" || created.Visibility != "org" {
		t.Fatalf("unexpected created channel: %+v", created)
	}

	// GET /api/v1/channels as Bob (org member)
	caller = channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/channels", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/channels status = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Channels []channels.ChannelSummary `json:"channels"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Channels) != 1 || listResp.Channels[0].ID != created.ID {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// POST /api/v1/channels/{id}/messages as Bob in org-wide channel
	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+created.ID+"/messages",
		bytes.NewBufferString(`{"body":"Hi everyone!","client_msg_id":"bob-1"}`)))
	if postRec.Code != http.StatusCreated {
		t.Fatalf("POST message status = %d, body = %s", postRec.Code, postRec.Body.String())
	}
	// Replay returns 200 OK
	replayRec := httptest.NewRecorder()
	mux.ServeHTTP(replayRec, httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+created.ID+"/messages",
		bytes.NewBufferString(`{"body":"Hi everyone!","client_msg_id":"bob-1"}`)))
	if replayRec.Code != http.StatusOK {
		t.Fatalf("POST message replay status = %d, want 200; body = %s", replayRec.Code, replayRec.Body.String())
	}

	// GET /api/v1/channels/{id}/messages
	msgsRec := httptest.NewRecorder()
	mux.ServeHTTP(msgsRec, httptest.NewRequest(http.MethodGet, "/api/v1/channels/"+created.ID+"/messages?limit=10", nil))
	if msgsRec.Code != http.StatusOK {
		t.Fatalf("GET messages status = %d, body = %s", msgsRec.Code, msgsRec.Body.String())
	}
	var msgsResp struct {
		Messages []channels.ChannelMessage `json:"messages"`
		HasMore  bool                      `json:"has_more"`
		LastSeq  int64                     `json:"last_seq"`
	}
	if err := json.Unmarshal(msgsRec.Body.Bytes(), &msgsResp); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if len(msgsResp.Messages) != 1 || msgsResp.LastSeq != 1 || msgsResp.HasMore {
		t.Fatalf("unexpected messages response: %+v", msgsResp)
	}

	// POST /api/v1/channels/{id}/read as Alice
	caller = channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	readRec := httptest.NewRecorder()
	mux.ServeHTTP(readRec, httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+created.ID+"/read",
		bytes.NewBufferString(`{"seq":1}`)))
	if readRec.Code != http.StatusOK {
		t.Fatalf("POST read status = %d, body = %s", readRec.Code, readRec.Body.String())
	}

	// PATCH /api/v1/channels/{id}
	patchRec := httptest.NewRecorder()
	mux.ServeHTTP(patchRec, httptest.NewRequest(http.MethodPatch, "/api/v1/channels/"+created.ID,
		bytes.NewBufferString(`{"topic":"Updated org announcements"}`)))
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH channel status = %d, body = %s", patchRec.Code, patchRec.Body.String())
	}

	// DELETE /api/v1/channels/{id}
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/v1/channels/"+created.ID, nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE channel status = %d, body = %s", delRec.Code, delRec.Body.String())
	}
}

func TestChannelReplyThreads(t *testing.T) {
	store, _, orgID, aliceID, bobID, _, _, _ := setupChannelsFixture(t)
	ctx := context.Background()

	ch, err := store.Create(ctx, orgID, aliceID, "threads", "Thread test", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// Post top-level message.
	parent, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "Top-level message", "", "", nil)
	if err != nil || !created || parent.ParentMessageID != nil {
		t.Fatalf("PostMessage parent = (%+v, created=%v, err=%v)", parent, created, err)
	}

	// Post 2 thread replies with parent_message_id.
	r1, created, err := store.PostMessage(ctx, orgID, bobID, false, ch.ID, "First reply", "reply-1", parent.ID, nil)
	if err != nil || !created || r1.ParentMessageID == nil || *r1.ParentMessageID != parent.ID {
		t.Fatalf("PostMessage reply 1 = (%+v, created=%v, err=%v)", r1, created, err)
	}
	r2, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "Second reply", "reply-2", parent.ID, nil)
	if err != nil || !created || r2.ParentMessageID == nil || *r2.ParentMessageID != parent.ID {
		t.Fatalf("PostMessage reply 2 = (%+v, created=%v, err=%v)", r2, created, err)
	}

	// Nested sub-threads are rejected.
	if _, _, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "Nested reply", "", r1.ID, nil); err == nil {
		t.Fatalf("expected nested reply to fail")
	}

	// ListMessages returns only top-level messages with reply_count == 2 and last_reply_at != nil.
	topMsgs, hasMore, lastSeq, err := store.ListMessages(ctx, orgID, aliceID, false, ch.ID, 0, 50)
	if err != nil || hasMore || lastSeq != 3 || len(topMsgs) != 1 {
		t.Fatalf("ListMessages = (len=%d, hasMore=%v, lastSeq=%d, err=%v)", len(topMsgs), hasMore, lastSeq, err)
	}
	if topMsgs[0].ID != parent.ID || topMsgs[0].ReplyCount != 2 || topMsgs[0].LastReplyAt == nil {
		t.Fatalf("unexpected top-level message reply stats: %+v", topMsgs[0])
	}

	// ListThreadReplies returns the 2 replies in chronological order.
	replies, hasMore, threadLastSeq, err := store.ListThreadReplies(ctx, orgID, bobID, false, ch.ID, parent.ID, 0, 50)
	if err != nil || hasMore || threadLastSeq != 3 || len(replies) != 2 {
		t.Fatalf("ListThreadReplies = (len=%d, hasMore=%v, lastSeq=%d, err=%v)", len(replies), hasMore, threadLastSeq, err)
	}
	if replies[0].ID != r1.ID || replies[1].ID != r2.ID {
		t.Fatalf("unexpected reply order: [%s, %s]", replies[0].ID, replies[1].ID)
	}

	// Verify HTTP handler supports POST with parent_message_id and GET ?parent_message_id=...
	caller := channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	postRec := httptest.NewRecorder()
	mux.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+ch.ID+"/messages",
		bytes.NewBufferString(`{"body":"Third reply via HTTP","parent_message_id":"`+parent.ID+`"}`)))
	if postRec.Code != http.StatusCreated {
		t.Fatalf("POST reply status = %d, body = %s", postRec.Code, postRec.Body.String())
	}

	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/channels/"+ch.ID+"/messages?parent_message_id="+parent.ID, nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET replies status = %d, body = %s", getRec.Code, getRec.Body.String())
	}
	var resp struct {
		Messages []channels.ChannelMessage `json:"messages"`
		HasMore  bool                      `json:"has_more"`
		LastSeq  int64                     `json:"last_seq"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode replies: %v", err)
	}
	if len(resp.Messages) != 3 || resp.Messages[2].Body != "Third reply via HTTP" {
		t.Fatalf("unexpected HTTP thread replies: %+v", resp.Messages)
	}
}

func TestChannelAttachmentsStoreAndHTTP(t *testing.T) {
	store, _, orgID, aliceID, bobID, _, _, _ := setupChannelsFixture(t)
	ctx := context.Background()
	objects := s3.NewMemoryStore()

	ch, err := store.Create(ctx, orgID, aliceID, "files", "Shared files", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// Read-only member Bob cannot upload attachments.
	if _, err := store.CreateAttachment(ctx, orgID, bobID, false, ch.ID, "secret.txt", "text/plain", 5, "k0"); err == nil {
		t.Fatalf("expected read-only member Bob to be forbidden from creating attachment")
	}

	// Owner Alice uploads two attachments via HTTP multipart form.
	var caller channels.Caller
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return caller, true },
	).WithObjects(objects)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	uploadFile := func(filename, contentType string, payload []byte) channels.ChannelAttachment {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
		hdr.Set("Content-Type", contentType)
		part, err := mw.CreatePart(hdr)
		if err != nil {
			t.Fatalf("CreatePart: %v", err)
		}
		if _, err := part.Write(payload); err != nil {
			t.Fatalf("Write part: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("Close multipart: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+ch.ID+"/attachments", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST attachment status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var att channels.ChannelAttachment
		if err := json.Unmarshal(rec.Body.Bytes(), &att); err != nil {
			t.Fatalf("decode attachment: %v", err)
		}
		if att.URL != "/api/v1/channels/"+ch.ID+"/attachments/"+att.ID {
			t.Fatalf("unexpected attachment url: %q", att.URL)
		}
		return att
	}

	caller = channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-data")
	pdfBytes := []byte("%PDF-1.4 fake pdf")
	imgAtt := uploadFile("diagram.png", "image/png", pngBytes)
	docAtt := uploadFile("spec.pdf", "application/pdf", pdfBytes)

	// Post a message with empty body and both attachments.
	msg, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "", "att-msg-1", "", []string{imgAtt.ID, docAtt.ID})
	if err != nil || !created {
		t.Fatalf("PostMessage with attachments = (%+v, created=%v, err=%v)", msg, created, err)
	}
	if len(msg.Attachments) != 2 || msg.Attachments[0].ID != imgAtt.ID || msg.Attachments[1].ID != docAtt.ID {
		t.Fatalf("unexpected bound attachments on PostMessage: %+v", msg.Attachments)
	}

	// Hydrated in ListMessages and ListMessagesAfter (without N+1).
	listed, _, _, err := store.ListMessages(ctx, orgID, bobID, false, ch.ID, 0, 10)
	if err != nil || len(listed) != 1 || len(listed[0].Attachments) != 2 {
		t.Fatalf("ListMessages hydrated attachments = (%+v, err=%v)", listed, err)
	}
	after, err := store.ListMessagesAfter(ctx, orgID, bobID, false, ch.ID, 0, 10)
	if err != nil || len(after) != 1 || len(after[0].Attachments) != 2 {
		t.Fatalf("ListMessagesAfter hydrated attachments = (%+v, err=%v)", after, err)
	}

	// Bob (read access) can download both attachments with proper Content-Disposition & security headers.
	caller = channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	imgRec := httptest.NewRecorder()
	mux.ServeHTTP(imgRec, httptest.NewRequest(http.MethodGet, imgAtt.URL, nil))
	if imgRec.Code != http.StatusOK || !bytes.Equal(imgRec.Body.Bytes(), pngBytes) {
		t.Fatalf("GET image attachment = (%d, %q)", imgRec.Code, imgRec.Body.String())
	}
	if got := imgRec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "inline;") {
		t.Fatalf("image Content-Disposition = %q, want inline", got)
	}
	if got := imgRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := imgRec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
		t.Fatalf("Cache-Control = %q, want private, max-age=3600", got)
	}

	docRec := httptest.NewRecorder()
	mux.ServeHTTP(docRec, httptest.NewRequest(http.MethodGet, docAtt.URL, nil))
	if docRec.Code != http.StatusOK || !bytes.Equal(docRec.Body.Bytes(), pdfBytes) {
		t.Fatalf("GET pdf attachment = (%d, %q)", docRec.Code, docRec.Body.String())
	}
	if got := docRec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment;") {
		t.Fatalf("pdf Content-Disposition = %q, want attachment", got)
	}
}

func TestChannelListMembersStoreAndHTTP(t *testing.T) {
	store, _, orgID, aliceID, bobID, carolID, adminID, teamID := setupChannelsFixture(t)
	ctx := context.Background()

	// 1. Private channel owned by Bob (so owner-first ordering is distinct from alphabetical).
	priv, err := store.Create(ctx, orgID, bobID, "bob-private", "Private notes", nil)
	if err != nil {
		t.Fatalf("Create private channel: %v", err)
	}
	privMembers, err := store.ListMembers(ctx, orgID, bobID, false, priv.ID)
	if err != nil {
		t.Fatalf("ListMembers(priv): %v", err)
	}
	if len(privMembers) != 1 || privMembers[0].ID != bobID || privMembers[0].AccessLevel != "owner" || privMembers[0].Label != "Bob" || privMembers[0].Email != "bob@example.com" {
		t.Fatalf("unexpected private members: %+v", privMembers)
	}
	// Unauthorized callers (Alice and org Admin) get not found on private channel.
	if _, err := store.ListMembers(ctx, orgID, aliceID, false, priv.ID); err == nil {
		t.Fatalf("expected unauthorized ListMembers(priv) for Alice to fail")
	}
	if _, err := store.ListMembers(ctx, orgID, adminID, true, priv.ID); err == nil {
		t.Fatalf("expected unauthorized ListMembers(priv) for Admin to fail")
	}

	// 2. Shared channel owned by Bob with team Engineering (Carol) = edit.
	// Expected members: Bob (owner), Admin (edit), Carol (edit) — ordered owner first, then LOWER(label) ASC.
	// Alice is NOT a member and should get 404.
	teamCh, err := store.Create(ctx, orgID, bobID, "eng-team", "Team channel", []access.Input{
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create team channel: %v", err)
	}
	teamMembers, err := store.ListMembers(ctx, orgID, carolID, false, teamCh.ID)
	if err != nil {
		t.Fatalf("ListMembers(teamCh): %v", err)
	}
	if len(teamMembers) != 3 {
		t.Fatalf("ListMembers(teamCh) len = %d, want 3: %+v", len(teamMembers), teamMembers)
	}
	if teamMembers[0].ID != bobID || teamMembers[0].AccessLevel != "owner" {
		t.Fatalf("teamMembers[0] = %+v, want Bob (owner)", teamMembers[0])
	}
	if teamMembers[1].ID != adminID || teamMembers[1].AccessLevel != "edit" {
		t.Fatalf("teamMembers[1] = %+v, want Admin (edit)", teamMembers[1])
	}
	if teamMembers[2].ID != carolID || teamMembers[2].AccessLevel != "edit" {
		t.Fatalf("teamMembers[2] = %+v, want Carol (edit)", teamMembers[2])
	}

	// 3. Org-wide channel owned by Carol with explicit edit grant to team Engineering (already Carol) and Alice=edit.
	// Expected order: Carol (owner), Admin (edit), Alice (edit, with avatar), Bob (read).
	orgCh, err := store.Create(ctx, orgID, carolID, "company-all", "Everyone", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
		{SubjectKind: access.SubjectUser, SubjectID: &aliceID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create org channel: %v", err)
	}
	orgMembers, err := store.ListMembers(ctx, orgID, bobID, false, orgCh.ID)
	if err != nil {
		t.Fatalf("ListMembers(orgCh): %v", err)
	}
	if len(orgMembers) != 4 {
		t.Fatalf("ListMembers(orgCh) len = %d, want 4: %+v", len(orgMembers), orgMembers)
	}
	if orgMembers[0].ID != carolID || orgMembers[0].AccessLevel != "owner" {
		t.Fatalf("orgMembers[0] = %+v, want Carol (owner)", orgMembers[0])
	}
	if orgMembers[1].ID != adminID || orgMembers[1].AccessLevel != "edit" {
		t.Fatalf("orgMembers[1] = %+v, want Admin (edit)", orgMembers[1])
	}
	if orgMembers[2].ID != aliceID || orgMembers[2].AccessLevel != "edit" || orgMembers[2].AvatarURL == nil || *orgMembers[2].AvatarURL != "https://cdn.example.com/alice.png" {
		t.Fatalf("orgMembers[2] = %+v, want Alice (edit, avatar)", orgMembers[2])
	}
	if orgMembers[3].ID != bobID || orgMembers[3].AccessLevel != "read" {
		t.Fatalf("orgMembers[3] = %+v, want Bob (read)", orgMembers[3])
	}

	// 4. HTTP endpoint GET /api/v1/channels/{id}/members.
	var caller channels.Caller
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// Unauthorized caller (Alice on teamCh) receives 404.
	caller = channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/channels/"+teamCh.ID+"/members", nil))
	if unauthRec.Code != http.StatusNotFound {
		t.Fatalf("GET unauthorized members status = %d, want 404; body = %s", unauthRec.Code, unauthRec.Body.String())
	}

	// Authorized caller (Bob on orgCh) receives 200 with {"members": [...]}.
	caller = channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, "/api/v1/channels/"+orgCh.ID+"/members", nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("GET org members status = %d, want 200; body = %s", okRec.Code, okRec.Body.String())
	}
	var resp struct {
		Members []channels.ChannelMember `json:"members"`
	}
	if err := json.Unmarshal(okRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode members response: %v", err)
	}
	if len(resp.Members) != 4 || resp.Members[0].ID != carolID || resp.Members[3].ID != bobID {
		t.Fatalf("unexpected HTTP members response: %+v", resp.Members)
	}
}
