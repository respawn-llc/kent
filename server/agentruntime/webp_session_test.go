package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"core/internal/testharness/runtimewirefixture"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/tools/readimage"
	"core/shared/imagefileio"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/toolspec"

	webpencoder "github.com/deepteams/webp"
)

func TestMain(m *testing.M) {
	imagefileio.ExitIfWorker(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(m.Run())
}

func TestNewSessionSavesModelWebPOutsideTranscript(t *testing.T) {
	store, client, _ := runSessionWithWebP(t)
	image := modelWebP(t, client.calls[1])
	transcript, err := os.ReadFile(filepath.Join(store.Dir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(transcript, []byte(base64.StdEncoding.EncodeToString(image.bytes))) {
		t.Fatal("Session transcript contains the WebP sent to the model")
	}
	if saved := savedSessionWebP(t, store); !bytes.Equal(saved, image.bytes) {
		t.Fatal("saved WebP differs from the model attachment")
	}
}

func TestSessionResumesWithSavedWebP(t *testing.T) {
	store, client, original := runSessionWithWebP(t)
	want := modelWebP(t, client.calls[1])
	if err := os.Rename(original, filepath.Join(filepath.Dir(original), "removed.png")); err != nil {
		t.Fatal(err)
	}
	reopened := mustOpenFileTestSession(t, store.Dir())
	if !reopened.UsesExternalWebP() {
		t.Fatal("reopening the Session lost its WebP storage layout")
	}
	next := &fakeClient{responses: []llm.Response{finalOutputItemResponse("Done")}}
	engine := mustNewTestEngine(t, reopened, next, tools.NewRegistry(), Config{
		Model: "gpt-6-luna", WebPRecovery: func(session.WebPArtifact) ([]byte, error) {
			t.Fatal("resume accessed the original despite having a valid saved copy")
			return nil, nil
		},
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	got := modelWebP(t, next.calls[0])
	if got.detail != want.detail || !bytes.Equal(got.bytes, want.bytes) {
		t.Fatal("resumed WebP differs from first attachment")
	}
}

func TestResumeAndCloneRecoverMissingWebP(t *testing.T) {
	for _, action := range []string{"resume", "clone"} {
		for _, originalAvailable := range []bool{true, false} {
			name := action + "-missing-original"
			if originalAvailable {
				name = action + "-matching-original"
			}
			t.Run(name, func(t *testing.T) {
				workspace := t.TempDir()
				source := createRuntimeTestSession(t, runtimeTestSessionPersistence, workspace, "ws", workspace)
				original := filepath.Join(workspace, "image.webp")
				writeTestWebP(t, original)
				client, _ := runImageTurn(t, source, workspace, filepath.Base(original), "view-call")
				want := modelWebP(t, client.calls[1])
				if err := os.Rename(filepath.Join(source.Dir(), "webp"), filepath.Join(t.TempDir(), "discarded")); err != nil {
					t.Fatal(err)
				}
				if !originalAvailable {
					if err := os.Remove(original); err != nil {
						t.Fatal(err)
					}
				}
				recoverOriginal := webpRecoveryForTest(t, filepath.Dir(original))
				cfg := Config{Model: "gpt-6-luna", WebPRecovery: recoverOriginal}
				store := mustOpenFileTestSession(t, source.Dir())
				if action == "clone" {
					options := append(runtimeTestSessionPersistence.Options(), session.WithWebPRecovery(recoverOriginal))
					record := session.PersistedSessionRecord{SessionDir: source.Dir(), Meta: new(source.Meta())}
					plan, err := session.PrepareClone(session.CreationTarget{
						SessionID: runtimeids.NewSessionID(), ContainerDir: filepath.Dir(source.Dir()), ContainerName: "ws",
						WorkspaceRoot: filepath.Dir(original), Category: sessioncontract.SessionCategorySubagent,
					}, record, nil, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true}, options...)
					if err != nil {
						t.Fatal(err)
					}
					store, err = session.MaterializeClone(t.Context(), plan, mustMaterializeTestEventLog(t, store), options...)
					if err != nil {
						t.Fatal(err)
					}
					cfg.WebPRecovery = func(session.WebPArtifact) ([]byte, error) {
						t.Fatal("clone left recovery to runtime activation")
						return nil, nil
					}
				}
				next := &fakeClient{responses: []llm.Response{finalOutputItemResponse("Done")}}
				engine := mustNewTestEngine(t, store, next, tools.NewRegistry(), cfg)
				if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
					t.Fatal(err)
				}
				assertModelCallCount(t, next, 1)
				if !originalAvailable {
					assertUnavailableWebP(t, next.calls[0])
					return
				}
				got := modelWebP(t, next.calls[0])
				if got.detail != want.detail || !bytes.Equal(got.bytes, want.bytes) || !bytes.Equal(savedSessionWebP(t, store), want.bytes) {
					t.Fatal("missing WebP was not restored and saved with exact bytes and detail")
				}
			})
		}
	}
}

func TestResumeRejectsChangedOriginalWithIdenticalPreparedWebP(t *testing.T) {
	workspace := t.TempDir()
	store := createRuntimeTestSession(t, runtimeTestSessionPersistence, workspace, "ws", workspace)
	original := filepath.Join(workspace, "image.png")
	var source bytes.Buffer
	if err := png.Encode(&source, image.NewNRGBA(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	source.Write(make([]byte, 110<<10))
	if err := os.WriteFile(original, source.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	client, _ := runImageTurn(t, store, workspace, "image.png", "view-call")
	_ = modelWebP(t, client.calls[1])
	if err := os.Rename(filepath.Join(store.Dir(), "webp"), filepath.Join(t.TempDir(), "discarded")); err != nil {
		t.Fatal(err)
	}
	source.WriteByte(1)
	if err := os.WriteFile(original, source.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	next := &fakeClient{responses: []llm.Response{finalOutputItemResponse("Done")}}
	reopened := mustOpenFileTestSession(t, store.Dir())
	engine := mustNewTestEngine(t, reopened, next, tools.NewRegistry(), Config{
		Model: "gpt-6-luna", WebPRecovery: webpRecoveryForTest(t, workspace),
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	assertModelCallCount(t, next, 1)
	assertUnavailableWebP(t, next.calls[0])
}

func TestWebPRestoreDistinguishesCancellationAndCacheErrors(t *testing.T) {
	workspace := t.TempDir()
	store := createRuntimeTestSession(t, runtimeTestSessionPersistence, workspace, "ws", workspace)
	writeTestWebP(t, filepath.Join(workspace, "image.webp"))
	runImageTurn(t, store, workspace, "image.webp", "view-call")
	cache := filepath.Join(store.Dir(), "webp")
	if err := os.Rename(cache, filepath.Join(t.TempDir(), "discarded")); err != nil {
		t.Fatal(err)
	}
	resume := func(recoverOriginal session.WebPRecovery) error {
		reopened := mustOpenFileTestSession(t, store.Dir())
		engine, err := New(reopened, mustMaterializeTestEventLog(t, reopened), &fakeClient{}, tools.NewRegistry(), Config{
			Model: "gpt-6-luna", WebPRecovery: recoverOriginal,
		})
		if err == nil {
			t.Fatalf("expected resume to report the failure, engine close: %v", engine.Close())
		}
		return err
	}
	if err := resume(func(session.WebPArtifact) ([]byte, error) { return nil, context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatalf("resume discarded cancellation: %v", err)
	}
	if err := os.WriteFile(cache, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := resume(func(session.WebPArtifact) ([]byte, error) {
		t.Fatal("resume tried original recovery after a cache error")
		return nil, nil
	}); errors.Is(err, context.Canceled) {
		t.Fatalf("cache error reported as cancellation: %v", err)
	}
}

func writeTestWebP(t *testing.T, path string) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	var encoded bytes.Buffer
	if err := webpencoder.Encode(&encoded, img, webpencoder.OptionsForPreset(webpencoder.PresetPicture, 85)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func webpRecoveryForTest(t *testing.T, workspace string) session.WebPRecovery {
	t.Helper()
	read, err := readimage.NewWebPRecovery(tools.FileAccessPolicyConfig{Context: runtimewirefixture.FilesystemContext(t, workspace)})
	if err != nil {
		t.Fatal(err)
	}
	return func(file session.WebPArtifact) ([]byte, error) {
		return read(t.Context(), file.OriginalPath, file.Raw, file.OriginalDigest)
	}
}

func TestCompactionReleasesDroppedWebP(t *testing.T) {
	store, _, _ := runSessionWithWebP(t)
	_ = savedSessionWebP(t, store)
	client := &fakeClient{responses: []llm.Response{
		finalOutputItemResponse("Summary"),
		finalOutputItemResponse("Done"),
	}}
	engine := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{
		Model: "gpt-6-luna", CompactionMode: "local",
	})
	scheduleManualCompactionAndWait(t, engine)
	files, err := os.ReadDir(filepath.Join(store.Dir(), "webp"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatal("committed replacement retained the dropped WebP file")
	}
	currentPage := mustEngineNewestSegmentPage(t, engine)
	oldPage := mustEngineSegmentPage(t, engine, currentPage.OlderCursor)
	fact := findToolFact(t, TranscriptCommittedRowFactsFromSnapshot(oldPage.Snapshot), "view-call")
	if fact.Tool.ViewedImageKind == nil {
		t.Fatal("the historical tool row lost the image presentation")
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	if err := llm.ValidateVisionInputs(client.calls[len(client.calls)-1].Items, false); err != nil {
		t.Fatalf("request after compaction: %v", err)
	}
}

func TestForkRecoversExpiredWebP(t *testing.T) {
	parent, client, original := runSessionWithWebP(t)
	want := modelWebP(t, client.calls[1])
	compactor := mustNewTestEngine(t, mustOpenFileTestSession(t, parent.Dir()), &fakeClient{responses: []llm.Response{
		finalOutputItemResponse("Fork point recorded"),
		finalOutputItemResponse("Summary"),
	}}, tools.NewRegistry(), Config{Model: "gpt-6-luna", CompactionMode: "local"})
	if _, err := compactor.SubmitUserMessage(t.Context(), "fork point"); err != nil {
		t.Fatal(err)
	}
	parent = mustOpenFileTestSession(t, parent.Dir())
	cut := userMessageSeqAt(t, parent, 2)
	scheduleManualCompactionAndWait(t, compactor)
	parent = mustOpenFileTestSession(t, parent.Dir())
	log := mustMaterializeTestEventLog(t, parent)
	path := filepath.Join(parent.Dir(), "events.jsonl")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"unchanged", "changed", "missing"} {
		t.Run(name, func(t *testing.T) {
			if name != "unchanged" {
				if err := os.Rename(original, original+".saved"); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Rename(original+".saved", original); err != nil {
						t.Error(err)
					}
				}()
			}
			if name == "changed" {
				writeTestWebP(t, original)
			}
			child, _, err := session.ForkAtUserMessage(log, cut, "Child", sessioncontract.SessionCategoryMain,
				session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true}, session.WithWebPRecovery(webpRecoveryForTest(t, filepath.Dir(original))))
			if err != nil {
				t.Fatal(err)
			}
			req := continueWebPSession(t, child, name != "unchanged")
			if name == "unchanged" {
				got := modelWebP(t, req)
				if got.detail != want.detail || !bytes.Equal(got.bytes, want.bytes) {
					t.Fatal("fork changed the recovered image or detail")
				}
			} else {
				assertUnavailableWebP(t, req)
				// A later resume uses the recorded outcome even with the original back.
				data, err := os.ReadFile(original + ".saved")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(original, data, 0o600); err != nil {
					t.Fatal(err)
				}
				assertUnavailableWebP(t, continueWebPSession(t, child, true))
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("fork modified the parent transcript", err)
			}
		})
	}
}

func continueWebPSession(t *testing.T, store *session.Store, unavailable bool) llm.Request {
	t.Helper()
	client := &fakeClient{responses: []llm.Response{finalOutputItemResponse("Done")}}
	engine := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-luna"})
	if unavailable {
		page := mustEngineNewestSegmentPage(t, engine)
		fact := findToolFact(t, TranscriptCommittedRowFactsFromSnapshot(page.Snapshot), "view-call")
		if !fact.Tool.IsError || fact.Tool.ViewedImageKind != nil {
			t.Fatal("unavailable image must be an ordinary tool error")
		}
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	assertModelCallCount(t, client, 1)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	return client.calls[0]
}

func assertUnavailableWebP(t *testing.T, req llm.Request) {
	t.Helper()
	if err := llm.ValidateVisionInputs(req.Items, false); err != nil {
		t.Fatal(err)
	}
	for _, item := range req.Items {
		if item.Type != llm.ResponseItemTypeFunctionCallOutput || item.CallID == nil || *item.CallID != "view-call" {
			continue
		}
		var output struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(item.Output, &output); err != nil || output.Error == "" {
			t.Fatalf("request did not report the unavailable image: %v", err)
		}
		return
	}
	t.Fatal("fork request did not include the original tool call's outcome")
}

func TestInlineWebPSessionResumesWithoutConversion(t *testing.T) {
	workspace := t.TempDir()
	store := mustCreateFileTestSession(t, workspace)
	meta := store.Meta()
	meta.ImageStorageLayout = nil
	if _, err := runtimeTestSessionPersistence.ObservePersistedStore(t.Context(), session.PersistedStorePublication{Snapshot: session.PersistedStoreSnapshot{
		SessionDir: store.Dir(), Meta: meta,
	}}); err != nil {
		t.Fatal(err)
	}
	store = mustOpenFileTestSession(t, store.Dir())
	client, original := runViewImage(t, store, workspace, "image.png", "view-call")
	image := modelWebP(t, client.calls[1])
	transcriptPath := filepath.Join(store.Dir(), "events.jsonl")
	transcript, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(transcript, []byte(base64.StdEncoding.EncodeToString(image.bytes))) {
		t.Fatal("v1 inline Session did not persist the attachment inline")
	}
	if _, err := os.Stat(filepath.Join(store.Dir(), "webp")); !os.IsNotExist(err) {
		t.Fatalf("unexpected separate storage in v1 inline Session: %v", err)
	}
	if err := os.Rename(original, original+".removed"); err != nil {
		t.Fatal(err)
	}
	store = mustOpenFileTestSession(t, store.Dir())
	next := &fakeClient{responses: []llm.Response{finalOutputItemResponse("Done")}}
	engine := mustNewTestEngine(t, store, next, tools.NewRegistry(), Config{Model: "gpt-6-luna"})
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	if got := modelWebP(t, next.calls[0]); got.detail != image.detail || !bytes.Equal(got.bytes, image.bytes) {
		t.Fatal("resume changed the v1 inline image")
	}
	after, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if store.UsesExternalWebP() || !bytes.HasPrefix(after, transcript) {
		t.Fatal("resume changed the v1 inline layout or prior transcript")
	}
}

func runSessionWithWebP(t *testing.T) (*session.Store, *fakeClient, string) {
	t.Helper()
	workspace := t.TempDir()
	store := createRuntimeTestSession(t, runtimeTestSessionPersistence, workspace, "ws", workspace)
	client, original := runViewImage(t, store, workspace, "image.png", "view-call")
	return store, client, original
}

func runViewImage(t *testing.T, store *session.Store, workspace, name, callID string) (*fakeClient, string) {
	t.Helper()
	original := filepath.Join(workspace, name)
	input, err := os.ReadFile("../tools/readimage/testdata/issue-308.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, input, 0o600); err != nil {
		t.Fatal(err)
	}
	return runImageTurn(t, store, workspace, name, callID)
}

func runImageTurn(t *testing.T, store *session.Store, workspace, name, callID string) (*fakeClient, string) {
	t.Helper()
	tool, err := readimage.New(readimage.Config{
		Access: tools.FileAccessPolicyConfig{Context: runtimewirefixture.FilesystemContext(t, workspace)}, Supported: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(struct {
		Path string `json:"path"`
	}{Path: name})
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("Viewing the image", llm.ToolCall{
			ID: runtimeids.ToolCallID(callID), Name: string(toolspec.ToolViewImage), Input: args,
		}),
		finalOutputItemResponse("Done"),
	}}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolViewImage, Handler: tool,
	}), Config{Model: "gpt-6-luna", EnabledTools: []toolspec.ID{toolspec.ToolViewImage}})
	if _, err := engine.SubmitUserMessage(t.Context(), "view image"); err != nil {
		t.Fatal(err)
	}
	assertModelCallCount(t, client, 2)
	return client, filepath.Join(workspace, name)
}

type modelWebPImage struct {
	bytes  []byte
	detail string
}

type modelWebPContent struct {
	Type   string `json:"type"`
	URL    string `json:"image_url"`
	Detail string `json:"detail"`
}

func modelWebP(t *testing.T, req llm.Request) modelWebPImage {
	t.Helper()
	images := modelWebPs(t, req)
	if len(images) == 0 {
		t.Fatal("model request has no image attachment")
	}
	return images[0]
}

func modelWebPs(t *testing.T, req llm.Request) []modelWebPImage {
	t.Helper()
	var images []modelWebPImage
	for _, item := range req.Items {
		var message struct {
			Content []modelWebPContent `json:"content"`
		}
		_ = json.Unmarshal(item.Raw, &message)
		if item.Type == llm.ResponseItemTypeFunctionCallOutput {
			_ = json.Unmarshal(item.Output, &message.Content)
		}
		for _, entry := range message.Content {
			if entry.Type != "input_image" {
				continue
			}
			body, valid := strings.CutPrefix(entry.URL, "data:image/webp;base64,")
			if !valid {
				t.Fatal("model attachment is not a WebP")
			}
			data, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				t.Fatal(err)
			}
			images = append(images, modelWebPImage{bytes: data, detail: entry.Detail})
		}
	}
	return images
}

func savedSessionWebP(t *testing.T, store *session.Store) []byte {
	t.Helper()
	dir := filepath.Join(store.Dir(), "webp")
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("saved images = %d, want 1", len(files))
	}
	data, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
