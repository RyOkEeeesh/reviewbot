// Package webhook は forge からの webhook を検証し、レビュー依頼のイベントに正規化する。
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
)

// maxBodyBytes を超える webhook は受け付けない。
const maxBodyBytes = 5 << 20

// Event は「bot にレビューが依頼された」ことを表す正規化済みのイベント。
type Event struct {
	Delivery string
	Ref      forge.PRRef
	HeadSHA  string
	// Auto は、担当者の追加ではなく変更要求で自動に起きたこと。
	Auto bool
	// RequestedBy は変更要求を出した人（Auto のときだけ）。直したらこの人に再レビューを依頼する。
	RequestedBy string
}

// ErrIgnored は検証は通ったが、レビュー対象ではないイベント。
type ErrIgnored struct{ Reason string }

func (e ErrIgnored) Error() string { return "ignored: " + e.Reason }

// VerifySignature は X-Forgejo-Signature（本文の HMAC-SHA256 の hex）を検証する。
func VerifySignature(secret, body []byte, signature string) bool {
	want, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil || len(want) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

type forgejoPayload struct {
	Action            string `json:"action"`
	Number            int64  `json:"number"`
	RequestedReviewer *struct {
		Login string `json:"login"`
	} `json:"requested_reviewer"`
	PullRequest *struct {
		State string `json:"state"`
		Draft bool   `json:"draft"`
		Head  struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"pull_request"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
}

// ParseForgejo は検証済みの本文を Event に変換する。対象外なら ErrIgnored を返す。
//
// Forgejo はレビュー依頼を X-Forgejo-Event: pull_request（X-Forgejo-Event-Type: pull_request_review_request）で送る。
// action が review_requested で、requested_reviewer が reviewer のものを拾う。
// それに加えて、autoAuthors の誰かが PR を開いた（action が opened）ときも、依頼なしで拾う。
func ParseForgejo(eventHeader string, body []byte, reviewer string, autoAuthors []string) (Event, error) {
	if eventHeader != "pull_request" {
		return Event{}, ErrIgnored{Reason: "event " + eventHeader}
	}
	var p forgejoPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return Event{}, fmt.Errorf("decode payload: %w", err)
	}
	if p.Action == "opened" && p.PullRequest != nil {
		for _, a := range autoAuthors {
			if strings.EqualFold(a, p.PullRequest.User.Login) {
				return openPR(p)
			}
		}
	}
	if p.Action != "review_requested" {
		return Event{}, ErrIgnored{Reason: "action " + p.Action}
	}
	if p.RequestedReviewer == nil || !strings.EqualFold(p.RequestedReviewer.Login, reviewer) {
		return Event{}, ErrIgnored{Reason: "requested reviewer is not " + reviewer}
	}
	return openPR(p)
}

// ParseForgejoFix は修正 bot が受けるイベントを Event に変換する。対象外なら ErrIgnored を返す。
//
//   - PR の担当者に fixer が足された（X-Forgejo-Event: pull_request、action が assigned）。本文からは誰が足されたかが
//     分からないので、今の担当者に fixer がいるかで見る（別の人が足されたときにも通る。そのときの扱いは受ける側で決める）
//   - fixer が作った PR に fixer 以外の誰かが変更要求を付けた（X-Forgejo-Event: pull_request_rejected）。Auto が true になり、
//     RequestedBy に変更要求を出した人が入る
func ParseForgejoFix(eventHeader string, body []byte, fixer string) (Event, error) {
	if eventHeader != "pull_request" && eventHeader != "pull_request_rejected" {
		return Event{}, ErrIgnored{Reason: "event " + eventHeader}
	}
	var p forgejoPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return Event{}, fmt.Errorf("decode payload: %w", err)
	}
	if p.PullRequest == nil {
		return Event{}, errors.New("payload has no pull_request")
	}
	if eventHeader == "pull_request_rejected" {
		if p.Sender.Login == "" {
			return Event{}, errors.New("payload has no sender")
		}
		if strings.EqualFold(p.Sender.Login, fixer) {
			return Event{}, ErrIgnored{Reason: "changes requested by fixer itself"}
		}
		if !strings.EqualFold(p.PullRequest.User.Login, fixer) {
			return Event{}, ErrIgnored{Reason: "pull request by " + p.PullRequest.User.Login}
		}
		ev, err := openPR(p)
		ev.Auto, ev.RequestedBy = true, p.Sender.Login
		return ev, err
	}
	if p.Action != "assigned" {
		return Event{}, ErrIgnored{Reason: "action " + p.Action}
	}
	for _, a := range p.PullRequest.Assignees {
		if strings.EqualFold(a.Login, fixer) {
			return openPR(p)
		}
	}
	return Event{}, ErrIgnored{Reason: fixer + " is not assigned"}
}

// openPR は open で draft でない PR のイベントだけを Event にする。
func openPR(p forgejoPayload) (Event, error) {
	if p.PullRequest == nil {
		return Event{}, errors.New("payload has no pull_request")
	}
	if p.PullRequest.State != "open" {
		return Event{}, ErrIgnored{Reason: "pull request is " + p.PullRequest.State}
	}
	if p.PullRequest.Draft {
		return Event{}, ErrIgnored{Reason: "pull request is draft"}
	}
	if p.Repository.Owner.Login == "" || p.Repository.Name == "" || p.Number <= 0 {
		return Event{}, errors.New("payload has no repository or number")
	}
	return Event{
		Ref: forge.PRRef{
			Forge:  "forgejo",
			Owner:  p.Repository.Owner.Login,
			Repo:   p.Repository.Name,
			Number: p.Number,
		},
		HeadSHA: p.PullRequest.Head.SHA,
	}, nil
}

// ForgejoHandler は Forgejo の webhook を受ける http.Handler。
// 検証して対象のイベントだけ Enqueue に渡し、処理の完了は待たずにすぐ応答する。
type ForgejoHandler struct {
	Secret []byte
	// Parse は検証済みの本文を Event にする（ParseForgejo か ParseForgejoFix を包んだもの）。
	Parse   func(eventHeader string, body []byte) (Event, error)
	Enqueue func(Event)
	Log     *slog.Logger
}

func (h *ForgejoHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !VerifySignature(h.Secret, body, r.Header.Get("X-Forgejo-Signature")) {
		h.Log.Warn("webhook signature mismatch", "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	delivery := r.Header.Get("X-Forgejo-Delivery")
	ev, err := h.Parse(r.Header.Get("X-Forgejo-Event"), body)
	var ign ErrIgnored
	switch {
	case errors.As(err, &ign):
		h.Log.Debug("webhook ignored", "delivery", delivery, "reason", ign.Reason,
			"event_type", r.Header.Get("X-Forgejo-Event-Type"))
		w.WriteHeader(http.StatusNoContent)
		return
	case err != nil:
		h.Log.Warn("webhook payload invalid", "delivery", delivery, "err", err)
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	ev.Delivery = delivery
	h.Log.Info("webhook accepted", "pr", ev.Ref, "head", ev.HeadSHA, "delivery", delivery)
	h.Enqueue(ev)
	w.WriteHeader(http.StatusAccepted)
}
