# Meta Lead Ads

A Connection is one Facebook Page: its ID (`pageId`) and a system user token (`accessToken`) with
`leads_retrieval`, `pages_show_list`, `pages_read_engagement`, `pages_manage_metadata`,
`pages_manage_ads` and `ads_management`. The reception settings hold the ID and secret of the
customer's own Meta app. Subscribing to `leads` registers the app's webhook and installs the app on the
Page. Meta keeps one address per app for all of its Pages, so an app that already sends its Page events
elsewhere is answered as `SETUP_REQUIRED` and keeps its address.

A webhook names up to a thousand leads by ID, and each becomes a Notification reference of its own.
`ResolveNotification` reads the lead and its form, and returns an Identify by email and a `Lead Form
Submitted` Track with the ad and the other answers. A lead without an email address is ignored. Meta
answers for a lead it cannot load for a while as for a deleted one, so both are answered with an
`issue`, which leaves the lead to be read again.
Without access to the ads the lead comes without the names of its ad and campaign.

`ListConsentForms` lists the Page's active forms with the checkboxes of their custom disclaimer. The
Track carries the person's answer to each, with its wording. A checkbox ticked from the start is left
out of both, since it shows no choice of the person.

Logo: [source](https://avatars.githubusercontent.com/u/69631?v=4&s=192)
