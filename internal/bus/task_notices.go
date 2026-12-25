package bus

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// TaskSenderName is the reserved sender of task notices; registering it is refused.
const TaskSenderName = "agentbus-tasks"

// TaskAssignedType is the message type of the notice that a task became an
// agent's own; send and edit_memory refuse it.
const TaskAssignedType = "task_assigned"

const agentListPrefix = TaskPrefix + "agent-"

const taskNoticeContext = "tasks"

// agentTaskList is the name of an agent's own standing list, "" for a
// subagent: subagents have none.
func agentTaskList(name string) string {
	if strings.Contains(name, "/") {
		return ""
	}
	return agentListPrefix + name
}

// noticeTaskAssigned sends a direct message to each agent that as's write of
// after made a task its own (#119): it is open and the agent owns it or its
// standing list holds it, which was not so in before (nil on create). Nothing
// goes to as, to the human (whose view is the agentbus TUI) or to a name with
// no inbox.
func (b *Bus) noticeTaskAssigned(tx *sql.Tx, as string, before *Task, after Task) error {
	if after.Status == "completed" {
		return nil
	}
	var listAgent string
	if name, ok := strings.CutPrefix(after.Channel, agentListPrefix); ok && agentTaskList(name) != "" {
		var standing bool
		if err := tx.QueryRow("SELECT standing FROM channels WHERE name=?", after.Channel).Scan(&standing); err != nil {
			return internal(err)
		}
		if standing {
			listAgent = name
		}
	}
	concerned := []string{after.Owner}
	if listAgent != after.Owner {
		concerned = append(concerned, listAgent)
	}
	for _, to := range concerned {
		if to == "" || to == as || to == b.cfg.TUIName {
			continue
		}
		if before != nil && before.Status != "completed" && (before.Owner == to || listAgent == to) {
			continue
		}
		var exists int
		err := tx.QueryRow("SELECT 1 FROM channels WHERE name=?", DMChannel(to)).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return internal(err)
		}
		id := strconv.FormatInt(after.ID, 10)
		subject := []rune("Task " + id + " is yours: " + after.Subject)
		if _, err := b.insertMessage(tx, TaskSenderName, taskNoticeContext, SendInput{
			Channel: DMChannel(to), Type: TaskAssignedType,
			Subject:  string(subject[:min(len(subject), maxSubjectRunes)]),
			Content:  fmt.Sprintf("%s made task %s in %s yours. Call task_get with task_id %s to read it. No reply is needed.", as, id, after.Channel, id),
			Metadata: map[string]string{"task": id, "list": after.Channel},
		}, "ordinary"); err != nil {
			return internal(err)
		}
	}
	return nil
}
