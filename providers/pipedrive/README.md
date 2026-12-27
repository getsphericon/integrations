# Pipedrive

The account is the personal API token of a Pipedrive user (`apiToken`), which sees the people and
deals its user sees. `CheckConnection` returns the company's ID as `account_id`. The `persons` stream
reads every person, or those changed in a period, with their labels, the owner's ID and the company's
own fields. An import whose cursor Pipedrive refuses starts over from the first page. Pipedrive names a field by a hash, so its property is the field's label with the start of
the hash, such as `custom.lead_source_9dc80c`; renaming the field in Pipedrive renames the property. A
text longer than 512 bytes is left out. A
company with Campaigns also has a marketing status for each person, which comes without a time.

The `deals` topic creates one webhook, authenticated by the `webhookPassword` of the reception
settings. It reports Deal Created, Deal Stage Changed, Deal Won and Deal Lost, each about the deal's
contact person. One change of a deal is one event: a deal added as won is Deal Created, and one that
is won while it changes stage is Deal Won. The callback returns a Notification reference named by the deal, with what the webhook said of it
in `facts`, and `ResolveNotification` reads the person's email and the names of the stage and pipeline.
Pipedrive pauses a webhook that fails ten times and loses what happens in that half hour, and no
stream recovers it.

Logo: [source](https://avatars.githubusercontent.com/u/191836?v=4&s=192)
