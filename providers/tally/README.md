# Tally

`providers/tally` is a Data source that uses an API key, which acts as the user who created it. The
account is that user's organization.

The `responses` topic takes the IDs of the forms to receive, at most 10. Each gets one webhook to the
address, signed with the caller's secret; a repeated call updates it. The webhook is removed from the
forms `previous_parameters` names and `parameters` no longer does; turning the topic off removes it
from the forms of both. Removals come first. A form created later is received once its ID is added.

A completed response is a `Form Submitted` event about the person who answered the form's one email
question; a response to a form with none or with several is ignored, and hidden fields are not read.
The event carries the form's ID and title and the choice, number, rating, date and time answers under
the titles of their questions, not free text, files, signatures, matrices or payments.

No consent is reported: Tally gives neither the form as the person saw it nor when they opened it.

The `responses` Import stream reads past completed responses of the named forms as events with the
same message IDs as the live ones. A response without a submission time or an email address is
reported as `skipped` and invalid, and one of a form with several email questions as unrepresentable.
A response deleted while its form is read can move another past the pages already read.

Logo: [source](https://avatars.githubusercontent.com/u/122534015?s=128&v=4)
