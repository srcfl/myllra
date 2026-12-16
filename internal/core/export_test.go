package core

// The delivery look's ways, for tests that hold one against the other.
const (
	ScanSQL = scanSQL
	OneSQL  = oneSQL
	SeekSQL = seekSQL
)

// LookAboveSeekingOver is LookAbove that seeks when the range is longer than seekOver: 0
// always seeks, math.MaxInt64 never does.
var LookAboveSeekingOver = lookAbove

// The open asks and the two queries over them, for the test that holds them against the old ones.
const (
	OpenAsksSQL        = openAsksSQL
	OpenForCallerQuery = openForCallerQuery
	OpenCountQuery     = openCountQuery
)

// FirstIDsFrom is the first message id at or after each time, as the overview finds it.
var FirstIDsFrom = firstIDsFrom

// The overview's queries, for the benchmark that times each on its own.
var PersonChannelsSQL = personChannelsSQL

const (
	ChannelDaysSQL       = channelDaysSQL
	OpenAsksByChannelSQL = openAsksByChannelSQL
	ActivitySQL          = activitySQL
	DoneDaysSQL          = doneDaysSQL
	AuthorsSQL           = authorsSQL
	AsksSQL              = asksSQL
	SeenAgentsSQL        = seenAgentsSQL
)
