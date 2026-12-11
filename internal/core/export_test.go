package core

// The delivery look's two ways, for tests that hold one against the other.
const (
	ScanSQL = scanSQL
	SeekSQL = seekSQL
)

// LookAboveSeekingOver is LookAbove that seeks when the range is longer than seekOver: 0
// always seeks, math.MaxInt64 never does.
var LookAboveSeekingOver = lookAbove

// FirstIDsFrom is the first message id at or after each time, as the overview finds it.
var FirstIDsFrom = firstIDsFrom

// DayStarts is the start of each of the last n days in UTC, as the overview counts them.
var DayStarts = dayStarts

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
