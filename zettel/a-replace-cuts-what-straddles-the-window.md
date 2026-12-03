# Replacing a window cuts the entries that straddle it, and keeps their outside parts

`schedule:replace` deletes what lies in a window and writes what the caller gives. Deleting only the entries whose *start* is inside the window leaves a movie
that began before it untouched: the new entries then overlap the movie, because the movie is still there from its start to its end. Deleting every entry that
*overlaps* the window is worse the other way: a movie that runs past the window loses its tail, and the last seconds the operator asked to keep vanish.

The replace removes the entries that overlap the window and re-inserts the parts of them that lie outside it, cut at the window edges (`ClipToWindow`). A movie
across the window becomes a head and a tail, and the tail goes on from where it stopped (`offset_s`). After the merge the whole schedule is checked again
(`CheckTimeline`, without a window), so a replace whose entries would run into an existing entry after the window is refused before anything is written.

The same check is what a command's edit already does (`CheckEntries`), and both run under the lock of [[commands-edit-the-schedule]]. The engine reads the
result second by second, so an overlap is not a cosmetic problem: it is two pictures claiming one second ([[one-second-segments-and-the-fade]]).
