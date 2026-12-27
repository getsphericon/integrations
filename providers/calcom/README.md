# Cal.com

`providers/calcom` is a Data source that uses an API key (`apiKey`) of the hosted Cal.com at
`api.cal.com`; self-hosted installations serve an older API and are not supported. `account_id` is the
user's UUID.

Turning on the `bookings` topic creates one webhook of the user with `BOOKING_CREATED`,
`BOOKING_SEAT_ACCEPTED`, `BOOKING_RESCHEDULED`, `BOOKING_CANCELLED` and `BOOKING_NO_SHOW_UPDATED`,
signed with the caller's secret of the address, passed as `webhookSecret` (`X-Cal-Signature-256`, without a
time). It receives the bookings of the user's own event types, not of team event types. A webhook already at
the address that cannot be updated is `SETUP_REQUIRED`.

A delivery becomes an `Identify` of the invitee and `Meeting Booked`, `Meeting Rescheduled` or
`Meeting Canceled`, with `eventTypeId`, `eventTypeName`, `startTime`, `endTime` and, for a
cancellation, `canceledBy` where Cal.com's address of who canceled tells it. The guests a booker names
get no event. In a seated booking each person has events of their own: what one of them does is about
them alone, and what the host does to the booking is about each. When a host moves a seated booking
into a time that already has one, Cal.com lists everyone in that time without saying who moved, so the
delivery is ignored. A host's request to reschedule is `Meeting Canceled`: the meeting is off and the
person may never book again. A booking by phone number alone is about that number. A booking made has
one message id, whether Cal.com reports it as created or rescheduled. Where a seat needs the host's
confirmation, it is booked once accepted: the first confirmation of a booking names no seat, so it too
is a reference that the booking is read for, and the import leaves out pending and rejected seats.

A no-show names only the booking and the person, so it is a reference that `ResolveNotification` reads
the booking for. It becomes `Meeting No-Show`, dated at the meeting's start, only for an invitee still
marked absent. A request to reschedule a booking with several people is read the same way.

The `bookings` stream imports the past bookings that the user hosts, as booked, rescheduled and no-show
events. Meetings the user only attends are left out. Cal.com keeps no time of a cancellation, so
cancellations are not imported, and an imported no-show is dated at the meeting's start.

Logo: [source](https://avatars.githubusercontent.com/u/79145102?v=4&s=192)
