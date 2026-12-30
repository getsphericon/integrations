# Calendly

`providers/calendly` is a Data source that uses a personal access token (`accessToken`) with
`users:read`, `organizations:read`, `scheduled_events:read`, `webhooks:read` and `webhooks:write`. The
token of an organization owner or admin reads the whole organization, and `account_id` is the
organization's id. Any other member's token reads that member's meetings, and `account_id` is the
user's id. A connection keeps the scope of its `account_id` when the member's role changes: a member
made an admin still reads their own meetings, and an organization's connection whose member lost the
role is `PERMISSION_DENIED`. A token of another account is `INVALID_CREDENTIALS`. Turning a topic
off removes the webhook from whichever scope the token can list.

Turning on the `meetings` topic creates one webhook of `invitee.created`, `invitee.canceled` and
`invitee_no_show.created` at the address, signed with the caller's secret of the address, passed as
`signingKey`. An active webhook with these events is kept, and one Calendly disabled is replaced.
Calendly offers these events on every plan, the free one too. If Calendly still asks for a paid
plan, or a webhook already at the address cannot be replaced, the answer is `SETUP_REQUIRED`.

A delivery becomes an `Identify` of the invitee and `Meeting Booked`, `Meeting Rescheduled`,
`Meeting Canceled` or `Meeting No-Show`, with `eventTypeId`, `eventTypeName`, `startTime`, `endTime`
and, for a cancellation, `canceledBy` (`host` or `invitee`). A rescheduling is one event: the
cancellation Calendly sends for the old booking is ignored. Each invitee of a group meeting has events
of their own. Answers to booking questions and cancellation reasons are never read, and no consent is
recorded.

The `meetings` stream imports the past meetings as the same events with the same message ids, reading
each meeting's invitees with a request of its own.

Logo: [source](https://avatars.githubusercontent.com/u/7584333?v=4&s=192)
