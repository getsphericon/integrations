# Webflow

`providers/webflow` is a Data source that uses a site token with `forms:read`, `sites:read` and
`sites:write`. The account is the token's site.

The `submissions` topic keeps one webhook of `form_submission` for every form of the site. Webflow
signs it with a secret of its own and gives that only when the webhook is made, so the response returns
`webhookSecret` and `webhookId` in `verification_settings`: a call that passes them back keeps the
webhook, and any other replaces it. A token that may not create webhooks is `PERMISSION_DENIED`.

A submission is a `Form Submitted` event about the person of its one email address; a submission with no
address or with several different ones is ignored. The webhook does not say which field asks for the
email, so the event is first a Notification reference. Resolving it reads the site's forms, and ignores
the submission unless an `Email` field holds the address. The event carries the form's element ID (its
form ID without one), its name and the yes/no and number answers under the names of the form's fields.
A number with more than six digits before the point, an answer to a field whose name speaks of a
password, PIN or code, and every other answer are left out; no phone number is reported. A number of any
other question is a property, so a form that asks for a date of birth or an identity number should not
be connected without need. A token without `forms:read` answers `PERMISSION_DENIED`, and the reference
stays to be resolved.

No consent is reported: Webflow does not keep what the person was shown.

The `submissions` Import stream reads the past submissions of every form of the site, one form after
another, as events with the same message IDs as the live ones. A submission with no address in an
`Email` field or without a time is reported as `skipped` and invalid, and one with several addresses as
unrepresentable. Submissions of deleted forms are not read, and one deleted while its form is read can
move another past the pages already read. The person is found by the form's fields as they are now, so
a submission older than a change of its email field may be skipped. A site with more than 10,000 forms
is an error.

Logo: [source](https://avatars.githubusercontent.com/u/1229663?s=128&v=4)
