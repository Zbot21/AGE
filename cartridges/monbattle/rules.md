# Monbattle

Two trainers battle, each with a team of three monsters of which one is in play.
You lose when your whole team has fainted. If both teams fall in the same turn, the
match is a draw.

## A turn

Both trainers choose in secret; then the choices run together as one turn.

- `use_move` lets your monster in play use one of its moves.
- `switch_monster` sends in another monster that has not fainted.

Switches come first, then moves by priority (`shell_guard` 4, `quick_jab` 1, all
others 0), then the faster monster. A tie is settled at random. A monster that has
fainted before its move does nothing. After each turn in which your monster in play
faints, you must send in another one before the next turn begins; that costs no time.

You see your own team in full. Of the other trainer's team you see only the monster in
play, its hp rounded up to 25, 50, 75 or 100 percent, and what has happened in the open.

## Damage

Damage grows with the power of the move and the attack of its user and shrinks with the
defense of the target. It varies by up to 10 percent.

| Attack | Double against | Half against |
| :-- | :-- | :-- |
| fire | grass | fire, water, rock |
| water | fire, rock | water, grass |
| grass | water, rock | grass, fire, air |
| spark | water, air | spark, grass |
| rock | fire, air | rock |
| air | grass | spark, rock |

| Move | Type | Power | Notes |
| :-- | :-- | :-- | :-- |
| `tackle` | normal | 24 | |
| `quick_jab` | normal | 16 | goes first |
| `ember` | fire | 16 | burns the target |
| `flare` | fire | 38 | hits 75 percent of the time |
| `splash_jet` | water | 26 | |
| `vine_lash` | grass | 26 | |
| `spark_bolt` | spark | 28 | hits 90 percent of the time |
| `rock_toss` | rock | 30 | hits 85 percent of the time |
| `gust` | air | 24 | |
| `siphon` | grass | 16 | heals its user by half the damage |
| `last_stand` | normal | 10 to 60 | stronger the more hp its user has lost |
| `shell_guard` | normal | | halves damage to its user for this turn and the next |
| `storm_call`, `rain_call` | | | change the weather |

A burning monster in play loses an eighth of its full hp after every turn.

## Weather and hazards

| Weather | Effect |
| :-- | :-- |
| clear | none |
| rain | water attacks 150 percent, fire attacks 50 percent |
| drought | fire attacks 150 percent, water attacks 50 percent |
| storm | spark attacks 150 percent; monsters in play that are not rock lose a sixteenth of their hp each turn |

A referee may change the weather, correct a monster or add a hazard between turns:
lava costs monsters in play that are not fire a tenth of their hp each turn, and spikes
cost a monster that switches in, unless it is air, an eighth, though never its last.
