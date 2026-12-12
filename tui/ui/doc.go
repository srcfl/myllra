// Package ui draws the chat client of package chat in a terminal, with Bubble Tea.
//
// Model is the state of the screen: which conversation is picked, what is being written, how far the
// view is scrolled. What there is to show comes from chat.Client, which answers at once, so neither
// Update nor View ever waits for the network; a message from the client's Changes brings the next look.
//
// Text that others wrote passes through clean or cleanLine before it is drawn: it could hold escape
// sequences, or characters that show nothing and carry text a person does not see.
package ui
