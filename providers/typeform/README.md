# Typeform

`providers/typeform` is a Data source that uses a personal token with `workspaces:read`, `forms:read`,
`responses:read` and `webhooks:write`, and the account's data center (`api.typeform.com`,
`api.eu.typeform.com` or `api.typeform.eu`). The account is the organization that owns its workspaces;
a token that sees several takes the `organizationId` account field, and without it stays with the
organization the check is given as `account_id`.

The `responses` topic takes the IDs of the forms to receive, at most 10. Each gets a webhook signed
with the caller's secret, tagged after the address. The webhook is removed from the forms
`previous_parameters` names and `parameters` no longer does; turning the topic off removes it from the
forms of both. Removals come first, so that a later failure leaves no dropped form sending. A form created later is received once its ID is added.

A completed response is a `Form Submitted` event about the person who answered the form's one email
question; a response to a form with none or with several is ignored, and hidden fields are not read.
The event carries the form's ID and title and the yes/no, number, date and choice answers under the
titles of their questions, not free text, files or payments. A response that answers a Legal, Yes/No
or Checkbox question is first a Notification reference, whose `id` is the response's, whose `facts`
hold the answers, names and times, and whose `person` names the email address and phone. Resolving it
reads the form for the question's description and whether it is required. Consent is reported only when the form was last updated before
the response landed, with the title, the description and the box label as the wording. Answers that
do not fit in the 16 KiB of `facts` are left out, and the event says `answersOmitted`; ticked consent
answers are never left out.

The `responses` Import stream reads past responses of the named forms as events with the same message
IDs as the live ones and without consent. A response without a submission time or an email address is
reported as `skipped` and invalid, and one of a form with several email questions as unrepresentable.
