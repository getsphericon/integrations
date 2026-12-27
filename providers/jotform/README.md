# Jotform

`providers/jotform` is a Data source that uses an API key and the host of the account's region: standard
(`api.jotform.com`), EU (`eu-api.jotform.com`) or HIPAA (`hipaa-api.jotform.com`). Reading takes a key
with Read Access; creating webhooks takes Full Access. The account is the region and the username. An
account in EU Safe mode takes the EU host; asked at another, Jotform redirects, which is
`SETUP_REQUIRED`.

The `submissions` topic takes the IDs of the forms to receive, at most 10. Each gets one webhook to the
address. Jotform does not sign its webhooks, so the address carries a random `token`, the caller's secret of
the address, passed as `webhookToken` in `verification_settings`. A form the key may not read is
`SETUP_REQUIRED` and keeps no other form from its webhook; one dropped from the list counts as gone. The body
is trusted only for the IDs of the form and the submission: a callback is a Notification reference, and
resolving it reads the submission with the API key. A deleted submission, and one of another account, is
ignored.

A submission is a `Form Submitted` event about the person who answered its email field; a submission
with no address or with several different ones is ignored. Hidden fields are not read. The event carries
the form's ID and title and the answers chosen from the form's own options, the numbers, ratings and
dates under the titles of their questions. Text a person typed, "Other" answers included, is left out. From a HIPAA account no answer becomes a
property, since a choice can tell of a person's health. Elsewhere the numbers and dates of any question
do, so a form that asks for a date of birth or an identity number should not be connected without need.

No consent is reported: Jotform does not tell what the person was shown.

The `submissions` Import stream reads the past submissions of the named forms as events with the same
message IDs as the live ones. A submission without an email address or a time is reported as `skipped`
and invalid, and one with several addresses as unrepresentable. A submission deleted while its form is
read can move another past the pages already read. The person is found by the form's email fields as
they are now, so a submission older than a change of them may be skipped.

Jotform counts API calls per day. A live submission takes three, and so does a page of 100 past ones.

Logo: [source](https://avatars.githubusercontent.com/u/1327995?s=128&v=4)
