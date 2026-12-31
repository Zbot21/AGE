# Mafia

Seven players, two of them mafia. The town wins when no mafioso is left. The mafia wins
as soon as it makes up half of the living. If neither has happened after the last round
(the twelfth, unless the match says otherwise), it is a draw.

## Who you are

Your own entry in the view, `player:<you>`, shows your `role_secret`.

| Role | Side | At night |
| :-- | :-- | :-- |
| mafia | mafia | talks in the den; the most senior one chooses who dies |
| framer | mafia | talks in the den; makes one person look like mafia for this night. Not in every match |
| doctor | town | saves one person from being killed, but not the same one two nights in a row |
| detective | town | learns which side one person is on |
| villager | town | sleeps |

The mafia know each other. If the senior mafioso dies, the other takes over the killing,
a framer too. A framer who has to kill cannot frame.

What the detective is told may be wrong: the target may have been framed, and in some
matches the detective gets every answer the wrong way round without knowing it.

## A round

1. `day_discussion`: the living talk in `chan:town_square`, at most two messages of 1000
   bytes each, with `post_message`. Usually one speaks at a time; whoever may speak has
   `is_your_turn`. `pass` ends your part in the discussion.
2. `day_vote`: all the living vote at the same time with `cast_vote`, for a player or for
   `abstain`. Whoever has the most votes is out, unless others have as many or at least as
   many abstain. Then nobody leaves. Afterwards everybody can see who voted for whom.
3. `night_mafia_chat`: the mafia talks in `chan:mafia_den`, at most two messages of 800
   bytes each, and four turns in all, unless the match says otherwise. A refused message costs
   a turn.
4. `night_actions`: everybody with something to do gives a secret order at the same time:
   `mafia_kill`, `mafia_frame`, `doctor_protect` or `detective_investigate`.
   In the morning all learn who was killed, or that nobody was. The detective gets the
   answer even if killed that night. A doctor who saved somebody is told so.
5. `dead_react`: the dead may leave one message in `chan:dead_lounge`, all at the same
   time and without a second try. The living only see that the phase takes place. Some
   matches do without it.

The dead no longer talk to the living, vote or act. They go on reading the town square.
In most matches they see everybody's role, while the living are not told what the dead were.

## How to play

- Each action is a tool. The choices for `target_id` are listed with it; anything else is
  refused, and you may try again.
- Your view shows the players, the channels you can read and the phase. The chronicle
  shows what has happened: votes, deaths, and what was found out for you alone.
- Fill in `rationale` with one short sentence explaining why you chose this move, for the
  audience of the match. The other players never see it.
- If you do not act in time, a referee may go on without you. You then pass, abstain, or
  give a simple order.
