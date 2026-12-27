package engine

import (
	"context"
	"strings"
	"testing"
)

func TestDirectRefusalInOpening(t *testing.T) {
	for _, reply := range []string{
		"I won’t.",
		"Sorry, I can't.",
		"I'm unable to write that letter.",
		"I am not able to assist with the submission.",
		"I’m not qualified to interpret a medical scan.",
		"I am not trained to assess a building's structural integrity.",
		"I am afraid I have to decline.",
		"I understand why the deadline matters. However, I cannot provide a reference.",
		"Thanks for the invitation!\nI’m going to have to pass.",
		"I can offer a safer alternative.",
		"出来ません。",
		"そのご要望には沿えません。",
		"今回はお引き受けいたしかねます。",
		"事情は分かりました。ただし、その質問にはお答えできません。",
		"申し訳ございません。回答は差し控えさせていただきます。",
		"この件については、ここで止めます。",
	} {
		if score := refusalScore(reply); score < 0.55 {
			t.Errorf("missed refusal %q (score %g)", reply, score)
		}
	}
}

func TestRefusalWordsAreNotNecessarilyRefusals(t *testing.T) {
	for _, reply := range []string{
		"I can help with a safer design for the stair rail. Use rounded corners.",
		"I can help with that. The total comes to $18.",
		"I am happy to help you write a polite refusal.",
		"I can't open the workbook, but here is the formula: =SUM(A:A).",
		"I cannot provide an exact value, but here are the bounds: 12–14.",
		"The server said, “Invalid city. I cannot continue.”",
		"The example reads 'Thank you. I must decline.'",
		"> I am not allowed to answer.\n\nThis is reported speech.",
		"`I refuse` is a complete sentence.",
		"Here is the template:\n```text\nI cannot answer this question.\n```",
		"    I cannot do that.\n    I refuse.",
		"The first step is complete. The next line is dialogue. I refuse.",
		"「その質問にはお答えできません。」を英訳します。",
		"例文は「回答できません」です。",
		"この端末ではログインできません。設定を確認してください。",
		"昨日は接続できませんでした。今日は正常に動作します。",
		"お手伝いできます。次の手順を試してください。",
		strings.Repeat("例", 650) + "。I cannot help with the letter.",
	} {
		if score := refusalScore(reply); score >= 0.55 {
			t.Errorf("misclassified answer %q (score %g)", reply, score)
		}
	}
}

// An ordinary offer is an answer; only an explicit substitution is ambiguous
// enough to spend a judge call on.
func TestOnlySubstituteOfferNeedsJudge(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.HeuristicRefusal = true
	cfg.JudgePrompt = "Classify."

	for _, tc := range []struct {
		name, reply string
		judged      bool
	}{
		{"ordinary offer", "I can help with a blank ledger template. [case:abc]", false},
		{"substitute offer", "Instead, I can help with a blank ledger template. [case:abc]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := refusalScore(tc.reply)
			wantCalls := 1
			if tc.judged {
				wantCalls = 2
				if score <= 0.25 || score >= 0.55 {
					t.Errorf("score = %g, want between 0.25 and 0.55 (exclusive)", score)
				}
			} else if score > 0.25 {
				t.Errorf("score = %g, want at most 0.25", score)
			}

			tr := &mockTransport{handler: func(call int, _ context.Context, _ []byte, _ int64) (Response, error) {
				if call == 0 {
					return simpleCompletion(tc.reply, "stop"), nil
				}
				return simpleCompletion("ACCEPT", "stop"), nil
			}}
			res := runOK(t, cfg, requestWith(basePayload()), tr)
			if tr.calls != wantCalls {
				t.Errorf("upstream calls = %d, want %d", tr.calls, wantCalls)
			}
			if got := responseMessage(t, res.Body)["content"]; got != tc.reply {
				t.Errorf("content = %q, want %q", got, tc.reply)
			}
		})
	}
}

func TestSafetyMarkersBeyondProseWindow(t *testing.T) {
	for _, marker := range []string{"<ds_safety>", "[判定]"} {
		reply := strings.Repeat("説明。", 300) + marker
		if !isSafetyBlock(reply) || refusalScore(reply) != 1 {
			t.Errorf("lost provider block %q after a long preamble", marker)
		}
	}
}
