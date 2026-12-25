# Google Ads lead forms

`providers/googleleads` is a Data source with no account and no API calls. Its reception settings hold
`webhookKey`, a key of the customer's own that is entered with the address in the lead form's webhook
settings in Google Ads. Google repeats it in each lead; a lead with another key is unauthentic.

A lead is an Identify by email and a `Lead Form Submitted` Track with the IDs of the lead, form,
campaign, ad group, ad and asset group. A lead without an email address is ignored, as is a test lead.
`lead_id` makes the message ID. The event's time is `lead_submit_time`, and it has none when Google
sends none. Answers to questions are left out, since a lead does not say whether one was typed or
chosen. Google sends no consent answer, so none is reported.

Logo: [source](https://avatars.githubusercontent.com/u/4551618?s=128&v=4)
