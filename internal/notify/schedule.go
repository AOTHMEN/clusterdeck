package notify

import (
	"fmt"

	"capi-dashboard/internal/schedule"
)

// CatSchedule: scheduled operations waiting for approval, started, done, failed, expired.
const CatSchedule = "schedule"

// ScheduleHook returns the callback of the scheduler that notifies the changes of status of its operations.
func ScheduleHook(n *Notifier) func(schedule.Op) {
	return func(o schedule.Op) {
		e := Event{Kind: "schedule." + o.Status, Category: CatSchedule, Severity: Info, Management: o.Management, Env: o.Env,
			Namespace: o.Namespace, Cluster: o.Cluster}
		where := fmt.Sprintf("%s/%s on %s", o.Namespace, o.Cluster, o.Management)
		window := o.Start.Format("2006-01-02 15:04") + " → " + o.End.Format("2006-01-02 15:04 MST")
		switch o.Status {
		case schedule.Pending:
			e.Severity = Warning
			e.Title = fmt.Sprintf("Approval needed: %s of %s", o.Describe(), where)
			e.Text = fmt.Sprintf("Requested by %s for %s.", o.RequestedBy, window)
		case schedule.Approved:
			e.Title = fmt.Sprintf("Scheduled: %s of %s", o.Describe(), where)
			e.Text = fmt.Sprintf("Window %s, approved by %s.", window, o.ApprovedBy)
		case schedule.Running:
			e.Title = fmt.Sprintf("Started: %s of %s", o.Describe(), where)
		case schedule.Done:
			e.Title = fmt.Sprintf("Done: %s of %s", o.Describe(), where)
		case schedule.Failed:
			e.Severity = Critical
			e.Title = fmt.Sprintf("Failed: %s of %s", o.Describe(), where)
		case schedule.Expired:
			e.Severity = Warning
			e.Title = fmt.Sprintf("Not run: %s of %s", o.Describe(), where)
		default: // rejected, cancelled
			e.Title = fmt.Sprintf("%s: %s of %s", map[string]string{schedule.Rejected: "Rejected", schedule.Cancelled: "Cancelled"}[o.Status], o.Describe(), where)
		}
		if o.Note != "" {
			e.Text += " Note: " + o.Note
		}
		if o.Status != schedule.Pending && o.Status != schedule.Approved && o.Message != "" {
			e.Text += " " + o.Message
		}
		n.Notify(e)
	}
}
