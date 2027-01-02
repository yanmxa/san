package tui

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/genai-io/san/internal/app/tui/chat"
	"github.com/genai-io/san/internal/app/tui/overlay"
	"github.com/genai-io/san/internal/auto"
	"github.com/genai-io/san/internal/llm"
	"github.com/genai-io/san/internal/voice"
	"github.com/genai-io/sdk-go/pkg/ai"
	"github.com/genai-io/sdk-go/pkg/realtime"
)

const (
	realtimeDialTimeout  = 15 * time.Second
	realtimeWriteTimeout = 5 * time.Second
)

type realtimeSessionOpener func(ctx context.Context, systemPrompt string, tools []ai.Schema) (auto.RealtimeSession, string, error)

type sdkRealtimeAdapter struct {
	sess      realtime.Session
	events    chan auto.RealtimeEvent
	stopCh    chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newSDKRealtimeAdapter(sess realtime.Session) *sdkRealtimeAdapter {
	a := &sdkRealtimeAdapter{
		sess:   sess,
		events: make(chan auto.RealtimeEvent, 64),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	go a.pump()
	return a
}

func (a *sdkRealtimeAdapter) pump() {
	// Close events before done so Close() waiting on <-a.done observes a closed Events().
	defer close(a.done)
	defer close(a.events)
	src := a.sess.Events()
	if src == nil {
		return
	}
	for {
		select {
		case <-a.stopCh:
			return
		case ev, ok := <-src:
			if !ok {
				return
			}
			mapped, emit := translateRealtimeEvent(ev)
			if !emit {
				continue
			}
			select {
			case a.events <- mapped:
			case <-a.stopCh:
				return
			}
		}
	}
}

func translateRealtimeEvent(ev realtime.Event) (auto.RealtimeEvent, bool) {
	switch ev.Type {
	case realtime.EventUserTranscript:
		return auto.RealtimeEvent{Type: auto.RealtimeEventUserTranscript, Text: ev.Text}, true
	case realtime.EventAssistantAudio:
		return auto.RealtimeEvent{Type: auto.RealtimeEventAssistantAudio, Audio: ev.Audio}, true
	case realtime.EventAssistantText:
		return auto.RealtimeEvent{Type: auto.RealtimeEventAssistantText, Text: ev.Text}, true
	case realtime.EventToolCall:
		if ev.ToolCall == nil {
			return auto.RealtimeEvent{}, false
		}
		return auto.RealtimeEvent{
			Type: auto.RealtimeEventToolCall,
			ToolCall: &auto.RealtimeToolCall{
				ID:   ev.ToolCall.ID,
				Name: ev.ToolCall.Name,
				Args: ev.ToolCall.Args,
			},
		}, true
	case realtime.EventInterrupted:
		return auto.RealtimeEvent{Type: auto.RealtimeEventInterrupted}, true
	case realtime.EventTurnComplete:
		return auto.RealtimeEvent{Type: auto.RealtimeEventTurnComplete}, true
	case realtime.EventError:
		return auto.RealtimeEvent{Type: auto.RealtimeEventError, Err: ev.Err}, true
	default:
		return auto.RealtimeEvent{}, false
	}
}

func (a *sdkRealtimeAdapter) SendAudio(ctx context.Context, pcm []byte) error {
	return a.sess.SendAudio(ctx, pcm)
}

func (a *sdkRealtimeAdapter) SendText(ctx context.Context, text string) error {
	return a.sess.SendText(ctx, text, true)
}

func (a *sdkRealtimeAdapter) SendToolResult(ctx context.Context, callID, name string, result map[string]any) error {
	return a.sess.SendToolResult(ctx, callID, name, result)
}

func (a *sdkRealtimeAdapter) Interrupt(ctx context.Context) error {
	return a.sess.Interrupt(ctx)
}

func (a *sdkRealtimeAdapter) Events() <-chan auto.RealtimeEvent {
	return a.events
}

func (a *sdkRealtimeAdapter) Close() error {
	var err error
	a.closeOnce.Do(func() {
		close(a.stopCh)
		err = a.sess.Close()
		<-a.done
	})
	return err
}

func (h *Host) voiceDuplexInstance() voice.DuplexAudio {
	if h.autoVoice.duplex != nil {
		return h.autoVoice.duplex
	}
	rec, _ := h.voiceRecorderInstance().(*voice.OSRecorder)
	h.autoVoice.duplex = voice.NewOSDuplexAudio(rec)
	return h.autoVoice.duplex
}

func (h *Host) realtimeVoiceActive() bool {
	return h.autoVoice.realtimeBridge != nil || h.autoVoice.realtimeOpening
}

func (h *Host) realtimeVoiceEchoLabel() string {
	if h.autoVoice.echoMode == voice.EchoGuardHeadphones {
		return "headphones"
	}
	return "ducking"
}

func (h *Host) realtimeVoiceStatus() (speaking bool, meter, mode string) {
	if h.autoVoice.realtimeBridge == nil {
		return false, "", ""
	}
	speaking = h.autoVoice.realtimeBridge.Speaking()
	if speaking {
		lvl := h.autoVoice.realtimeOutLevel
		if lvl < voiceMeterFloor {
			lvl = h.autoVoice.realtimeBridge.OutputLevel()
		}
		if lvl < 0.22 {
			// Keep a subtle live pulse while audio drains even if a chunk had a brief pause.
			lvl = 0.22
		}
		return true, renderVoiceWave(lvl, h.autoVoice.realtimeTick), "speaking"
	}
	if !h.autoVoice.realtimeHasLevel {
		return false, "", "opening mic…"
	}
	meter = renderVoiceWave(h.autoVoice.realtimeLevel, h.autoVoice.realtimeTick)
	if h.autoVoice.echoMode == voice.EchoGuardHeadphones {
		mode = "headphones"
	}
	return false, meter, mode
}

func (h *Host) realtimeVoiceMeter() string {
	_, meter, _ := h.realtimeVoiceStatus()
	return meter
}

func (h *Host) realtimeVoiceModeLabel() string {
	_, _, mode := h.realtimeVoiceStatus()
	return mode
}

func (h *Host) realtimeVoiceAvailability() (ready bool, backend, issue string) {
	duplex := h.voiceDuplexInstance()
	if !duplex.Available() {
		return false, "", "Requires sox or ffmpeg/ffplay"
	}
	backend = duplex.BackendName()
	if h.autoVoice.realtimeOpener != nil {
		return true, backend, ""
	}
	if _, err := llm.ResolveRealtimeTarget(h.voiceSettings()); err != nil {
		return false, backend, "Requires GEMINI_API_KEY or Vertex"
	}
	return true, backend, ""
}

func (h *Host) syncActiveVoicePanel() {
	vp, ok := h.activeOverlayComp.(*overlay.VoicePanel)
	if !ok || vp == nil {
		return
	}
	prev := vp.State()
	vp.SetState(h.buildVoicePanelState(prev.Status, prev.StatusErr))
}

func (h *Host) syncActiveVoicePanelStatus(status string, isErr bool) {
	vp, ok := h.activeOverlayComp.(*overlay.VoicePanel)
	if !ok || vp == nil {
		return
	}
	vp.SetState(h.buildVoicePanelState(status, isErr))
}

func (h *Host) startRealtimeVoice() {
	if h.realtimeVoiceActive() {
		return
	}
	duplex := h.voiceDuplexInstance()
	if !duplex.Available() {
		h.addAnnotation(chat.AnnotationWarning, "Live voice requires a continuous audio backend (install sox or ffmpeg/ffplay).")
		h.redraw()
		return
	}
	opener := h.autoVoice.realtimeOpener
	if opener == nil {
		settings := h.voiceSettings()
		opener = func(ctx context.Context, systemPrompt string, tools []ai.Schema) (auto.RealtimeSession, string, error) {
			sess, target, err := llm.OpenRealtimeSession(ctx, settings, systemPrompt, tools)
			if err != nil {
				return nil, "", err
			}
			return newSDKRealtimeAdapter(sess), formatRealtimeModelLabel(target.Model), nil
		}
	}
	h.stopAllVoice()

	h.autoVoice.realtimeGen++
	gen := h.autoVoice.realtimeGen
	owner := h.session
	echoMode := h.autoVoice.echoMode
	openCtx, openCancel := context.WithCancel(h.sessionBackgroundContext())
	h.autoVoice.realtimeOpenCancel = openCancel
	h.autoVoice.realtimeOpening = true
	h.autoVoice.realtimeLastErr = ""
	h.autoVoice.realtimeHasLevel = false
	h.autoVoice.realtimeLevel = 0
	h.autoVoice.realtimeOutLevel = 0
	h.autoVoice.realtimeTick = 0
	h.autoVoice.realtimeSpeaking = false
	h.syncVoiceComposer()
	h.refreshStatus()
	h.syncActiveVoicePanel()
	h.redraw()

	snap := h.buildFastSnapshot(h.foregroundBusy())
	sysPrompt := auto.BuildRealtimeSystemPrompt(snap, h.customSwitchInstruction())
	tools := auto.RealtimeToolDeclarations()
	backendName := duplex.BackendName()
	async := h.isRunning() && h.engine != nil
	engine := h.engine

	// When started while the TUI event loop is running, drop late callbacks
	// after shutdown instead of executing them off the UI goroutine.
	dispatchUI := func(fn func()) {
		if async {
			if !h.isRunning() || engine == nil {
				return
			}
			engine.Update(fn)
			return
		}
		fn()
	}

	runOpen := func() {
		// Dial the remote realtime session with a bounded timeout before opening
		// OS mic/speaker pipelines so credential or network failures never spin
		// up audio hardware or hang indefinitely.
		dialCtx, dialCancel := context.WithTimeout(openCtx, realtimeDialTimeout)
		sess, modelLabel, err := opener(dialCtx, sysPrompt, tools)
		dialCancel()
		if err != nil {
			openCancel()
			h.finishRealtimeOpenError(async, engine, owner, gen, fmt.Sprintf("Live voice connection failed: %v", err))
			return
		}
		in, err := duplex.OpenInput(openCtx)
		if err != nil {
			_ = sess.Close()
			openCancel()
			h.finishRealtimeOpenError(async, engine, owner, gen, fmt.Sprintf("Live voice mic failed: %v", err))
			return
		}
		out, err := duplex.OpenOutput(openCtx, voice.PCMOutputSampleRate)
		if err != nil {
			_ = in.Close()
			_ = sess.Close()
			openCancel()
			h.finishRealtimeOpenError(async, engine, owner, gen, fmt.Sprintf("Live voice speaker failed: %v", err))
			return
		}
		guarded := &voice.EchoGuardedInput{
			Input:  in,
			Output: out,
			Mode:   echoMode,
		}

		closeHandles := func() {
			openCancel()
			doClose := func() {
				_ = guarded.Close()
				_ = out.Close()
				_ = sess.Close()
			}
			if async {
				go doClose()
				return
			}
			doClose()
		}

		attach := func() {
			if h.session != owner || h.autoVoice.realtimeGen != gen {
				closeHandles()
				return
			}
			h.autoVoice.realtimeOpening = false
			h.autoVoice.realtimeOpenCancel = nil
			h.autoVoice.realtimeModelLabel = cmp.Or(strings.TrimSpace(modelLabel), "Gemini Live")

			bridge, err := auto.StartRealtimeBridge(openCtx, auto.RealtimeBridgeConfig{
				Session: sess,
				Input:   guarded,
				Output:  out,
				Callbacks: auto.RealtimeCallbacks{
					Snapshot: func(cbCtx context.Context) (auto.Snapshot, bool) {
						if !async {
							return h.buildFastSnapshot(h.foregroundBusy()), true
						}
						if !h.isRunning() || engine == nil {
							return auto.Snapshot{}, false
						}
						ch := make(chan auto.Snapshot, 1)
						engine.Update(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							ch <- h.buildFastSnapshot(h.foregroundBusy())
						})
						select {
						case s := <-ch:
							return s, true
						case <-cbCtx.Done():
							return auto.Snapshot{}, false
						}
					},
					OnUserTranscript: func(delta string) {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.appendRealtimeUserTranscript(delta)
						})
					},
					OnAssistantText: func(delta string) {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.appendRealtimeAssistantText(delta)
						})
					},
					OnTurnComplete: func() {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.finishRealtimeTurn(false)
							h.autoVoice.realtimeSpeaking = false
							h.syncVoiceComposer()
							h.refreshStatus()
							h.redraw()
						})
					},
					OnBargeIn: func() {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							// Only finalize on barge-in when an assistant reply is in progress;
							// otherwise preserve any partial user utterance being transcribed.
							if h.autoVoice.realtimeAssistMsg != nil {
								h.finishRealtimeTurn(true)
							}
							h.autoVoice.realtimeSpeaking = false
							h.autoVoice.realtimeOutLevel = 0
							h.syncVoiceComposer()
							h.refreshStatus()
							h.redraw()
						})
					},
					OnDelegate: func(instruction string) string {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.finishRealtimeTurn(false)
							if h.submitRealtimeInstruction(instruction, false) {
								h.appendDocumentNode(chat.NewFastActionAnnotation("delegated to System 2"))
								h.redraw()
							}
						})
						return "delegated to System 2"
					},
					OnSteer: func(instruction string) string {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							if h.autoVoice.realtimeAssistMsg != nil {
								h.finishRealtimeTurn(false)
							}
							if !h.foregroundBusy() && !h.promptActive() && h.activeOverlay == nil {
								h.finishRealtimeTurn(false)
								h.submitRealtimeInstruction(instruction, false)
								return
							}
							h.autoFast.markSteered()
							h.routeState.RecentSteer = true
							h.pendingQueue.push(instruction, nil)
							h.refreshQueuePreview()
							h.appendDocumentNode(chat.NewFastActionAnnotation("queued for next step"))
							h.redraw()
						})
						return "queued for next step"
					},
					OnInterrupt: func(instruction string) string {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							if h.autoVoice.realtimeAssistMsg != nil {
								h.finishRealtimeTurn(false)
							}
							h.autoFast.markSteered()
							h.routeState.RecentSteer = true
							h.appendDocumentNode(chat.NewFastActionAnnotation("interrupted current turn"))
							if h.foregroundBusy() {
								h.pendingQueue.pushFront(instruction, nil, true)
								h.refreshQueuePreview()
								h.Interrupt()
							} else {
								h.finishRealtimeTurn(false)
								h.submitRealtimeInstruction(instruction, true)
							}
							h.redraw()
						})
						return "interrupted and restarted"
					},
					OnError: func(err error) {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							msg := fmt.Sprintf("Live voice: %v", err)
							h.autoVoice.realtimeLastErr = msg
							h.addAnnotation(chat.AnnotationWarning, msg)
							h.syncActiveVoicePanelStatus(msg, true)
							h.redraw()
						})
					},
					OnIdleTimeout: func() {
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.addAnnotation(chat.AnnotationInfo, "Live voice paused after idle timeout")
							h.syncActiveVoicePanelStatus("Live voice paused after idle timeout", false)
							h.redraw()
						})
					},
					OnClose: func() {
						// Always release openCtx even when stopRealtimeVoice already
						// bumped realtimeGen or the TUI event loop has stopped.
						openCancel()
						dispatchUI(func() {
							if h.session != owner || h.autoVoice.realtimeGen != gen {
								return
							}
							h.stopRealtimeTicker()
							h.finishRealtimeTurn(false)
							h.autoVoice.realtimeBridge = nil
							h.autoVoice.realtimeEcho = nil
							h.autoVoice.realtimeHasLevel = false
							h.autoVoice.realtimeLevel = 0
							h.autoVoice.realtimeOutLevel = 0
							h.autoVoice.realtimeSpeaking = false
							h.syncVoiceComposer()
							h.refreshStatus()
							h.syncActiveVoicePanel()
							h.redraw()
						})
					},
				},
			})
			if err != nil {
				closeHandles()
				msg := fmt.Sprintf("Live voice failed to start: %v", err)
				h.autoVoice.realtimeLastErr = msg
				h.addAnnotation(chat.AnnotationWarning, msg)
				h.syncVoiceComposer()
				h.refreshStatus()
				h.syncActiveVoicePanelStatus(msg, true)
				h.redraw()
				return
			}

			guarded.SetMode(h.autoVoice.echoMode)
			h.autoVoice.realtimeBridge = bridge
			h.autoVoice.realtimeEcho = guarded
			h.startRealtimeTicker(owner, gen)
			connMsg := fmt.Sprintf("Live voice connected (%s · %s)", backendName, h.realtimeVoiceEchoLabel())
			h.addAnnotation(chat.AnnotationSuccess, connMsg)
			h.syncVoiceComposer()
			h.refreshStatus()
			h.syncActiveVoicePanelStatus(connMsg, false)
			h.redraw()
		}
		if async {
			if !h.isRunning() {
				closeHandles()
				return
			}
			engine.Update(attach)
			return
		}
		attach()
	}

	if async {
		go runOpen()
		return
	}
	runOpen()
}

func formatRealtimeModelLabel(modelID string) string {
	id := strings.TrimSpace(modelID)
	if id == "" {
		return "Gemini Live"
	}
	if strings.Contains(strings.ToLower(id), "gemini") {
		return "Gemini Live"
	}
	return id
}

func (h *Host) appendRealtimeUserTranscript(delta string) {
	if delta == "" {
		return
	}
	// If the previous assistant reply was still open when the user started a
	// new spoken turn, finalize it before opening the next user message.
	if h.autoVoice.realtimeAssistMsg != nil {
		h.finishRealtimeTurn(false)
	}
	h.autoVoice.realtimeUserBuf.WriteString(delta)
	text := strings.TrimSpace(h.autoVoice.realtimeUserBuf.String())
	if text == "" || text == h.autoVoice.realtimeUserText {
		return
	}
	h.autoVoice.realtimeUserText = text
	if h.autoVoice.realtimeUserMsg == nil {
		um := chat.NewUserMessage(text)
		liveModel := cmp.Or(h.autoVoice.realtimeModelLabel, "Gemini Live")
		liveKey := displayModelKey(liveModel, "")
		if h.lastDisplayedModel != liveKey {
			um.SetAutoRoute(chat.AutoRouteTransition{
				Show:   true,
				Model:  liveModel,
				Reason: "live",
			})
		}
		h.lastDisplayedModel = liveKey
		h.appendDocumentNode(um)
		h.autoVoice.realtimeUserMsg = um
	} else {
		h.autoVoice.realtimeUserMsg.SetContent(text)
	}
	h.redraw()
}

func (h *Host) appendRealtimeAssistantText(delta string) {
	if delta == "" {
		return
	}
	h.autoVoice.realtimeAssistBuf.WriteString(delta)
	text := strings.TrimSpace(h.autoVoice.realtimeAssistBuf.String())
	if text == "" || text == h.autoVoice.realtimeAssistText {
		return
	}
	h.autoVoice.realtimeAssistText = text
	if h.autoVoice.realtimeAssistMsg == nil {
		am := chat.NewAssistantMessage(chat.ThinkingHidden)
		am.SetText(text)
		h.appendDocumentNode(am)
		h.allAssistants = append(h.allAssistants, am)
		h.autoVoice.realtimeAssistMsg = am
	} else {
		h.autoVoice.realtimeAssistMsg.SetText(text)
	}
	h.redraw()
}

func (h *Host) finishRealtimeTurn(interrupted bool) {
	userText := strings.TrimSpace(h.autoVoice.realtimeUserBuf.String())
	assistText := strings.TrimSpace(h.autoVoice.realtimeAssistBuf.String())
	if h.autoVoice.realtimeAssistMsg != nil {
		h.autoVoice.realtimeAssistMsg.Finish(interrupted)
	}
	if userText != "" && assistText != "" {
		h.recordFastExchange(auto.Exchange{
			Question: userText,
			Answer:   assistText,
			Action:   auto.ActionReply,
		})
	}
	h.autoVoice.realtimeUserMsg = nil
	h.autoVoice.realtimeUserText = ""
	h.autoVoice.realtimeUserBuf.Reset()
	h.autoVoice.realtimeAssistMsg = nil
	h.autoVoice.realtimeAssistText = ""
	h.autoVoice.realtimeAssistBuf.Reset()
}

func (h *Host) startRealtimeTicker(owner any, gen uint64) {
	h.stopRealtimeTicker()
	if !h.isRunning() || h.engine == nil {
		return
	}
	stop := make(chan struct{})
	h.autoVoice.realtimeTickerStop = stop
	engine := h.engine
	go func() {
		ticker := time.NewTicker(voiceTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-engine.Done():
				return
			case <-ticker.C:
				if !h.isRunning() {
					return
				}
				engine.Update(func() {
					if h.session != owner || h.autoVoice.realtimeGen != gen || h.autoVoice.realtimeBridge == nil {
						return
					}
					h.pollRealtimeMeter()
				})
			}
		}
	}()
}

func (h *Host) stopRealtimeTicker() {
	if h.autoVoice.realtimeTickerStop != nil {
		close(h.autoVoice.realtimeTickerStop)
		h.autoVoice.realtimeTickerStop = nil
	}
}

func (h *Host) pollRealtimeMeter() {
	if h.autoVoice.realtimeBridge == nil {
		return
	}
	h.autoVoice.realtimeTick++
	if h.autoVoice.realtimeEcho != nil {
		sample := h.autoVoice.realtimeEcho.ReadLevel()
		if sample.Sampled {
			level := sample.Level
			if math.IsNaN(level) || level < 0 {
				level = 0
			} else if level > 1 {
				level = 1
			}
			h.autoVoice.realtimeHasLevel = true
			if level > h.autoVoice.realtimeLevel {
				h.autoVoice.realtimeLevel += (level - h.autoVoice.realtimeLevel) * voiceMeterAttack
			} else {
				h.autoVoice.realtimeLevel += (level - h.autoVoice.realtimeLevel) * voiceMeterRelease
			}
		} else {
			h.autoVoice.realtimeLevel *= voiceMeterDecay
		}
		if h.autoVoice.realtimeLevel < voiceMeterFloor {
			h.autoVoice.realtimeLevel = 0
		}
	}
	speaking := h.autoVoice.realtimeBridge.Speaking()
	if speaking {
		outTarget := h.autoVoice.realtimeBridge.OutputLevel()
		if math.IsNaN(outTarget) || outTarget < 0 {
			outTarget = 0
		} else if outTarget > 1 {
			outTarget = 1
		}
		if outTarget > h.autoVoice.realtimeOutLevel {
			h.autoVoice.realtimeOutLevel += (outTarget - h.autoVoice.realtimeOutLevel) * voiceMeterAttack
		} else {
			h.autoVoice.realtimeOutLevel += (outTarget - h.autoVoice.realtimeOutLevel) * voiceMeterRelease
		}
	} else {
		h.autoVoice.realtimeOutLevel = 0
	}
	statusChanged := speaking != h.autoVoice.realtimeSpeaking
	h.autoVoice.realtimeSpeaking = speaking
	if statusChanged {
		h.syncVoiceComposer()
	}
	h.refreshStatus()
	h.redraw()
}

func (h *Host) finishRealtimeOpenError(async bool, engine interface{ Update(func()) }, owner any, gen uint64, msg string) {
	deliver := func() {
		if h.session != owner || h.autoVoice.realtimeGen != gen {
			return
		}
		h.autoVoice.realtimeOpening = false
		h.autoVoice.realtimeOpenCancel = nil
		h.autoVoice.realtimeLastErr = msg
		h.addAnnotation(chat.AnnotationWarning, msg)
		h.syncVoiceComposer()
		h.refreshStatus()
		h.syncActiveVoicePanelStatus(msg, true)
		h.redraw()
	}
	if async {
		if !h.isRunning() || engine == nil {
			return
		}
		engine.Update(deliver)
		return
	}
	deliver()
}

// submitRealtimeInstruction dispatches a model-generated System 1 tool
// instruction safely to System 2 without ever executing slash commands.
func (h *Host) submitRealtimeInstruction(instruction string, forceFront bool) bool {
	text := strings.TrimSpace(instruction)
	if text == "" {
		return false
	}
	if h.promptActive() || h.activeOverlay != nil || h.foregroundBusy() {
		if forceFront {
			h.pendingQueue.pushFront(text, nil, true)
		} else {
			h.pendingQueue.push(text, nil)
		}
		h.refreshQueuePreview()
		h.redraw()
		return true
	}
	if h.handleDeskDirectSubmission(text) {
		h.recordInputHistory(text, true)
		return true
	}
	// Bypass slash-command parsing on model-generated tool arguments so
	// untrusted context cannot trigger local slash commands.
	if h.dispatchTurnWithVoice(text, text, true, true, nil) {
		h.recordInputHistory(text, true)
		return true
	}
	return false
}

func (h *Host) stopRealtimeVoice() {
	wasActive := h.realtimeVoiceActive()
	h.stopRealtimeTicker()
	h.finishRealtimeTurn(false)
	h.autoVoice.realtimeGen++
	h.autoVoice.realtimeOpening = false
	h.autoVoice.realtimeHasLevel = false
	h.autoVoice.realtimeLevel = 0
	h.autoVoice.realtimeOutLevel = 0
	h.autoVoice.realtimeSpeaking = false
	if h.autoVoice.realtimeOpenCancel != nil {
		h.autoVoice.realtimeOpenCancel()
		h.autoVoice.realtimeOpenCancel = nil
	}
	bridge := h.autoVoice.realtimeBridge
	h.autoVoice.realtimeBridge = nil
	h.autoVoice.realtimeEcho = nil
	if bridge != nil {
		// Cancel synchronously so any blocked UI Snapshot callback unblocks
		// immediately, and close asynchronously when the TUI event loop is active.
		bridge.Cancel()
		if h.isRunning() {
			go func() { _ = bridge.Close() }()
		} else {
			_ = bridge.Close()
		}
	}
	if wasActive {
		h.syncVoiceComposer()
		h.refreshStatus()
		h.syncActiveVoicePanel()
	}
}

func (h *Host) bargeInRealtimeVoice() {
	bridge := h.autoVoice.realtimeBridge
	if bridge == nil || !bridge.Speaking() {
		return
	}
	parent := h.sessionBackgroundContext()
	run := func() {
		ctx, cancel := context.WithTimeout(parent, realtimeWriteTimeout)
		defer cancel()
		_ = bridge.BargeIn(ctx)
	}
	if h.isRunning() {
		go run()
		return
	}
	run()
}

func (h *Host) injectRealtimeBrief(req auto.BriefRequest) bool {
	bridge := h.autoVoice.realtimeBridge
	if bridge == nil {
		return false
	}
	req.Snapshot.LastError = h.autoFast.lastError
	summary := strings.TrimSpace(auto.FallbackBrief(req))
	if summary == "" {
		return true
	}
	parent := h.sessionBackgroundContext()
	run := func() {
		ctx, cancel := context.WithTimeout(parent, realtimeWriteTimeout)
		defer cancel()
		_ = bridge.InjectSystemUpdate(ctx, summary)
	}
	if h.isRunning() {
		go run()
		return true
	}
	run()
	return true
}

func (h *Host) applyRealtimeVoiceToggle(enable bool) (string, bool) {
	if !enable {
		if h.realtimeVoiceActive() {
			h.stopRealtimeVoice()
			h.redraw()
			return "Live voice stopped", false
		}
		return "Live voice is already off", false
	}
	if h.realtimeVoiceActive() {
		return "Live voice is already active", false
	}
	ready, _, issue := h.realtimeVoiceAvailability()
	if !ready {
		return issue, true
	}
	h.startRealtimeVoice()
	if h.autoVoice.realtimeBridge != nil {
		return "Live voice connected", false
	}
	if h.autoVoice.realtimeOpening {
		return "Connecting to Gemini Live…", false
	}
	if h.autoVoice.realtimeLastErr != "" {
		return h.autoVoice.realtimeLastErr, true
	}
	return "Live voice failed to start", true
}

func (h *Host) applyRealtimeEchoMode(mode voice.EchoGuardMode, emitAnnotation bool) string {
	h.autoVoice.echoMode = mode
	if h.autoVoice.realtimeEcho != nil {
		h.autoVoice.realtimeEcho.SetMode(mode)
	}
	msg := "Live echo guard: Speaker (ducking)"
	if mode == voice.EchoGuardHeadphones {
		msg = "Live echo guard: Headphones (full duplex)"
	}
	if emitAnnotation {
		h.addAnnotation(chat.AnnotationInfo, msg)
	}
	h.syncVoiceComposer()
	h.refreshStatus()
	h.redraw()
	return msg
}

func (h *Host) handleVoiceLiveCommand(args []string) {
	if len(args) == 0 {
		if h.realtimeVoiceActive() {
			h.stopRealtimeVoice()
			h.addAnnotation(chat.AnnotationInfo, "Live voice stopped")
			h.redraw()
			return
		}
		h.startRealtimeVoice()
		return
	}
	switch args[0] {
	case "on", "start":
		h.startRealtimeVoice()
	case "off", "stop":
		if h.realtimeVoiceActive() {
			h.stopRealtimeVoice()
			h.addAnnotation(chat.AnnotationInfo, "Live voice stopped")
			h.redraw()
		}
	case "ducking", "headphones", "full", "duplex":
		h.applyRealtimeEchoMode(voice.ParseEchoGuardMode(args[0]), true)
	default:
		h.addAnnotation(chat.AnnotationInfo, "Usage: /voice live [on|off|ducking|headphones]")
		h.redraw()
	}
}
