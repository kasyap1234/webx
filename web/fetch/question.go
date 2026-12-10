package fetch

// question.go — the "question" read format: highlights first, then (only
// when an LLM is configured) an answer grounded strictly in those
// highlights with [n] citations. With no LLM it returns the top highlights
// and a null answer — never a fabricated one.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// CitationVerifier checks each [n] marker in answer against the text of
// passage n — serve's ALCE-style VerifyCitations satisfies it.
type CitationVerifier func(answer string, evidenceByN map[int]string) (verified, unverified []int)

// QuestionOptions tunes AnswerQuestion.
type QuestionOptions struct {
	HighlightOptions
	Verify CitationVerifier // optional groundedness check
}

// QuestionResult is highlights plus the grounded answer, if one could be made.
type QuestionResult struct {
	Question    string  `json:"question"`
	Answer      *string `json:"answer"` // null without an LLM, an LLM error, or no evidence
	Model       string  `json:"model,omitempty"`
	Citations   []int   `json:"citations,omitempty"`            // markers the verifier supports
	Unverified  []int   `json:"unverified_citations,omitempty"` // markers it could not support
	AnswerError string  `json:"answer_error,omitempty"`
	HighlightSet
}

// LLMConfigured reports whether the operator pointed webx at a chat model.
// The Ollama default alone does not count: asking an endpoint nobody set up
// would turn every question into a connection error.
func LLMConfigured() bool {
	return os.Getenv("WEBX_LLM_BASE") != "" || os.Getenv("WEBX_LLM_MODEL") != "" || os.Getenv("WEBX_LLM_KEY") != ""
}

const questionSystem = "You answer a question about a web page using ONLY the numbered passages provided. " +
	"Cite every claim with the [n] marker of the passage that supports it. Do not use outside knowledge. " +
	"If the passages do not contain the answer, say exactly: The page does not say."

// AnswerQuestion runs highlights for question over md, then answers from
// them when an LLM is configured.
func AnswerQuestion(ctx context.Context, md, question string, o QuestionOptions) *QuestionResult {
	res := &QuestionResult{
		Question:     question,
		HighlightSet: ExtractHighlights(ctx, md, question, o.HighlightOptions),
	}
	if len(res.Highlights) == 0 || !LLMConfigured() {
		return res
	}
	text, err := LLMChat(ctx, questionSystem, questionPrompt(question, res.Highlights), false)
	if err != nil {
		res.AnswerError = err.Error()
		return res
	}
	res.Answer, res.Model = &text, llmModel()
	if o.Verify != nil {
		evidence := make(map[int]string, len(res.Highlights))
		for i, h := range res.Highlights {
			evidence[i+1] = h.Text
		}
		res.Citations, res.Unverified = o.Verify(text, evidence)
	}
	return res
}

// questionPrompt numbers the highlights so [n] maps to Highlights[n-1].
func questionPrompt(question string, hs []Highlight) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Question: %s\n\nPassages:\n", question)
	for i, h := range hs {
		b.WriteString("[" + strconv.Itoa(i+1) + "]")
		if h.HeadingPath != "" {
			b.WriteString(" (" + h.HeadingPath + ")")
		}
		b.WriteString("\n" + h.Text + "\n\n")
	}
	return b.String()
}
