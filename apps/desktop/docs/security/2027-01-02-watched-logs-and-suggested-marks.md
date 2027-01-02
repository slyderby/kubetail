# Security record — watched logs and suggested marks, 2 January 2027

**Subject:** Local-Server follows the logs of every service of a cluster whose Logs page the user
opened, keeps what it learns from them on disk, opens incidents from them, and can ask a model which entries matter. The living model
is [security-model.md](../security-model.md) (MON-22 to MON-27); the decisions are
[learn a service's norm](../../../../local-server/docs/adr/2027-01-02-learn-what-a-services-log-usually-holds-on-the-users-machine.md)
[raise what repeats](../../../../local-server/docs/adr/2027-01-02-raise-a-log-entrys-importance-by-how-often-it-repeats.md)
and [suggest a mark](../../../../local-server/docs/adr/2027-01-02-suggest-a-log-patterns-mark-with-the-model-the-user-picks.md).

## What widens

**Kubetail reads logs with nobody looking.** Every service of a cluster being read is tailed for as
long as Local-Server runs, as the user's own account on that cluster. A cluster is read from the
first time the user opens its Logs page, until they pause it there.

**Log text is kept in durable data.** A service's file holds each pattern and one entry of it. The log
cache already holds whole logs, under `<cache>`; this file is under `<data>` and stays for 7
days after the service's last pod, or until the cluster goes. A rule that counts a field keeps its
values there, which can be a user's id, address or e-mail, no longer than the rule's longest step but
for the last to come to each.

**A model can read log text that no chat asked for.** With a suggestion model picked, each new kind
of entry of every service being read goes to that model's provider unasked.

**A log's text can open an incident.** Its entry rides the incident's detail, and so the brief of a
triage. Of an entry that repeats it also names the value it was counted for.

## What holds it

- **No model reads a watched log until the user picks one.** No row, a NULL or a value Kubetail
  cannot use is no model (`TestTheLogSuggestionModelRoundTrips`), and without one nothing is asked
  (`TestNoModelIsAskedUntilOneIsPicked`).
- **What a model is sent is narrow.** One pattern, one entry of it and the patterns of that service
  the user marked, with no name of the service or its cluster, as JSON that no value can close
  (`TestAQuestionHoldsTheEntryAndTheUsersMarks`). At most 120 questions an hour
  (`TestAnHourHoldsSoManyQuestions`).
- **Lines are redacted before they are learnt**, as a page for a model is, so neither the file nor a
  question holds a secret redaction knows (`TestAServiceIsReadWholeFromADayBackRedacted`).
- **A suggestion changes nothing.** Only the user's rule is read by the detector
  (`TestEachNewPatternGetsOneSuggestion`), and a suggestion fills the window in and saves nothing
  (`logs-page/rule-card.test.tsx`).
- **What a rule counts is bounded**, so no log can fill the memory with values of its own
  (`TestATallyIsBounded`), and neither can entries below a warning (`TestTheOrdinaryPatternsAreBounded`).
- **The file is the user's alone.** It is written owner-only (`TestSaveIsOwnerOnly`) under a folder
  the sandbox and the file tools never open, and deleted after the service or with its cluster
  (`TestAServiceThatIsGoneIsForgottenInAWeek`, `TestAWatchGoesWithItsCluster`).
- **An incident from a log is bounded and fenced as any other** (`TestALogsTextFitsAReading`), and
  its triage is the read-only monitoring session.

## Residuals

- Redaction is hygiene, never a boundary: a secret of a shape it does not know reaches the file, and
  the provider of a picked model.
- The hour's count of questions starts again with Local-Server.
- Whoever can write to a service's log can write a new kind of entry to open an incident, or word a
  failure as one the user marked unimportant to open none. Cluster-state monitoring is unaffected.
- Whoever can write to a service's log can come to any step of a rule, and so raise an incident to
  critical. With more than 1000 values at once, those written longest ago are counted from zero.
- A model misled by an entry's text suggests the wrong mark. The user sees the entry beside it.
