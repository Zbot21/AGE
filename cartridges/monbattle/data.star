# Species and moves as plain data. Moves with a "script" are run by moves.star.

SPECIES = {
    "emberling": {"hp": 60, "attack": 55, "defense": 40, "speed": 65, "moves": ["tackle", "ember", "last_stand"]},
    "tidefin": {"hp": 72, "attack": 45, "defense": 55, "speed": 40, "moves": ["tackle", "shell_guard", "last_stand"]},
}

MOVES = {
    "tackle": {"power": 24},
    "ember": {"power": 16, "burns": True},
    "shell_guard": {"script": "shell_guard"},
    "last_stand": {"script": "last_stand"},
}

GUARD_TIME = 2  # how long shell_guard lasts, in game time
BURN_SHARE = 8  # burn takes 1/8 of max hp each turn
STORM_SHARE = 16
