# Pipedrive

The account is the personal API token of a Pipedrive user (`apiToken`), which sees the people and
deals its user sees. `CheckConnection` returns the company's ID as `account_id`. The `persons` stream
reads every person, or those changed in a period, with their labels, the owner's ID and the company's
own fields. An import whose cursor Pipedrive refuses starts over from the first page. Pipedrive names a field by a hash, so its property is the field's label with the start of
the hash, such as `custom.lead_source_9dc80c`; renaming the field in Pipedrive renames the property. A
text longer than 512 bytes is left out. A
company with Campaigns also has a marketing status for each person, which comes without a time.

No address is `email_proven`: Pipedrive does not document the values of `doi_status`, its double opt-in.

The `deals` topic creates one webhook, authenticated by the `webhookPassword` of the reception
settings. It reports Deal Created, Deal Stage Changed, Deal Won and Deal Lost, each about the deal's
contact person. One change of a deal is one event: a deal added as won is Deal Created, and one that
is won while it changes stage is Deal Won. The callback returns a Notification reference named by the deal, with what the webhook said of it
in `facts`, and `ResolveNotification` reads the person's email and the names of the stage and pipeline.

A [webhook](https://pipedrive.readme.io/docs/guide-for-webhooks-v2) carries the deal as of the change and, in
`previous`, the fields that changed ([example](https://pipedrive.readme.io/docs/webhooks-v2-migration-guide)). A `status`
that became `won`, or a deal added with it, is a winning, and one that was `won` tells that the deal left Won: a deal
that is only reopened is then Deal Reopened. The winning is dated by the deal's `update_time` in that webhook, which a
retry repeats. It is not `won_time`, since a user [can set that](https://support.pipedrive.com/en/article/how-can-i-edit-the-deal-won-time)
to any day, and two winnings could then have one. The amount and the currency are those of that moment: a later change is
not reported. A deleted deal is not reported as one that left Won.

Pipedrive pauses a webhook that fails ten times and loses what happens in that half hour, and no
stream recovers it.

Logo: [source](https://avatars.githubusercontent.com/u/191836?v=4&s=192)
