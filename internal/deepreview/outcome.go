package deepreview

import (
	"errors"
	"strings"
)

const (
	outcomeComplete   = "complete"
	outcomeNoChange   = "no-change"
	outcomeIncomplete = "incomplete"
	outcomeFailed     = "failed"
	outcomeCanceled   = "canceled"

	publicationNotAttempted = "not-attempted"
	publicationPushed       = "pushed"
	publicationPRCreated    = "pr-created"

	exitCodeIncomplete = 2
)

type terminalOutcome string

type incompleteRunError struct {
	cause error
}

func (e *incompleteRunError) Error() string {
	if e == nil || e.cause == nil {
		return "run ended incomplete"
	}
	return e.cause.Error()
}

func (e *incompleteRunError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newIncompleteRunError(cause error) error {
	if cause == nil {
		cause = NewDeepReviewError("run ended incomplete")
	}
	var already *incompleteRunError
	if errors.As(cause, &already) {
		return cause
	}
	return &incompleteRunError{cause: cause}
}

func isIncompleteRunError(err error) bool {
	var target *incompleteRunError
	return errors.As(err, &target)
}

func reviewExitCode(err error, interrupted bool) int {
	if interrupted || isInterruptError(err) {
		return 130
	}
	if isIncompleteRunError(err) {
		return exitCodeIncomplete
	}
	if err != nil {
		return 1
	}
	return 0
}

func (d DeliveryResult) publicationState() string {
	switch d.Publication {
	case publicationNotAttempted, publicationPushed, publicationPRCreated:
		return d.Publication
	}
	if strings.TrimSpace(d.PRURL) != "" {
		return publicationPRCreated
	}
	if strings.TrimSpace(d.PushedRefspec) != "" || strings.TrimSpace(d.CommitsURL) != "" {
		return publicationPushed
	}
	return publicationNotAttempted
}

func (d DeliveryResult) showPRURL() bool {
	return d.publicationState() == publicationPRCreated && strings.TrimSpace(d.PRURL) != ""
}

func (d DeliveryResult) showCommitsURL() bool {
	switch d.publicationState() {
	case publicationPushed, publicationPRCreated:
		return strings.TrimSpace(d.CommitsURL) != ""
	default:
		return false
	}
}

func (o *Orchestrator) setLastDelivery(delivery *DeliveryResult) {
	if o == nil {
		return
	}
	var stored *DeliveryResult
	if delivery != nil {
		copyValue := *delivery
		stored = &copyValue
	}
	o.stateMu.Lock()
	o.lastDelivery = stored
	o.stateMu.Unlock()
}

func (o *Orchestrator) setOutcome(outcome terminalOutcome) {
	if o == nil {
		return
	}
	o.stateMu.Lock()
	o.outcome = outcome
	o.stateMu.Unlock()
}

func (o *Orchestrator) hasPublishedDelivery() bool {
	delivery := o.LastDelivery()
	if delivery == nil {
		return false
	}
	switch delivery.publicationState() {
	case publicationPushed, publicationPRCreated:
		return true
	default:
		return false
	}
}

func (o *Orchestrator) noteSummaryDiagnostic(err error) {
	if o == nil || err == nil {
		return
	}
	o.stateMu.Lock()
	if o.summaryDiagnostic == nil {
		o.summaryDiagnostic = err
	} else {
		o.summaryDiagnostic = errors.Join(o.summaryDiagnostic, err)
	}
	o.stateMu.Unlock()
}

func (o *Orchestrator) SummaryDiagnostic() error {
	if o == nil {
		return nil
	}
	o.stateMu.RLock()
	diag := o.summaryDiagnostic
	o.stateMu.RUnlock()
	return diag
}

func (o *Orchestrator) Outcome() string {
	if o == nil {
		return ""
	}
	o.stateMu.RLock()
	outcome := o.outcome
	o.stateMu.RUnlock()
	return string(outcome)
}

// noteObservationalSummaryError keeps a published or incomplete result when
// only the operator summary failed. A run that has not published still fails.
func (o *Orchestrator) noteObservationalSummaryError(err error) error {
	if err == nil {
		return nil
	}
	delivery := o.LastDelivery()
	incomplete := delivery != nil && delivery.Incomplete
	if o.hasPublishedDelivery() || incomplete {
		o.noteSummaryDiagnostic(err)
		return nil
	}
	return err
}

func (o *Orchestrator) acceptDeliverySummary(delivery DeliveryResult, summaries []string) error {
	o.setLastDelivery(&delivery)
	if err := o.writeFinalSummary(delivery, summaries); err != nil {
		if kept := o.noteObservationalSummaryError(err); kept != nil {
			return kept
		}
	}
	if delivery.Incomplete {
		reason := strings.TrimSpace(delivery.IncompleteReason)
		if reason == "" {
			reason = "delivery did not finish"
		}
		return newIncompleteRunError(NewDeepReviewError("%s", reason))
	}
	return nil
}
