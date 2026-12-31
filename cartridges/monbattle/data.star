# The rulebook as plain data. To add a species or a move, add an entry here; only
# a move with a "script" also needs a function in moves.star.

SPECIES = {
    "emberling": {"type": "fire", "hp": 60, "attack": 55, "defense": 40, "speed": 65, "moves": ["tackle", "ember", "flare", "last_stand"]},
    "tidefin": {"type": "water", "hp": 72, "attack": 45, "defense": 55, "speed": 40, "moves": ["tackle", "splash_jet", "shell_guard", "last_stand"]},
    "thornback": {"type": "grass", "hp": 80, "attack": 42, "defense": 60, "speed": 30, "moves": ["tackle", "vine_lash", "siphon", "shell_guard"]},
    "voltkit": {"type": "spark", "hp": 54, "attack": 58, "defense": 36, "speed": 80, "moves": ["quick_jab", "spark_bolt", "storm_call"]},
    "cragmaw": {"type": "rock", "hp": 84, "attack": 52, "defense": 64, "speed": 22, "moves": ["tackle", "rock_toss", "shell_guard"]},
    "galewing": {"type": "air", "hp": 58, "attack": 50, "defense": 42, "speed": 65, "moves": ["quick_jab", "gust", "rain_call", "last_stand"]},
}

# power       damage before attack, defense and type count
# accuracy    percent chance to hit, 100 if absent
# priority    higher goes first whatever the speed, 0 if absent
# burn_chance percent chance to burn a target that is not burning yet
# script      runs a function of moves.star instead of the plain strike
# estimate    what a bot takes for the power of a scripted move
MOVES = {
    "tackle": {"type": "normal", "power": 24},
    "quick_jab": {"type": "normal", "power": 16, "priority": 1},
    "ember": {"type": "fire", "power": 16, "burn_chance": 100},
    "flare": {"type": "fire", "power": 38, "accuracy": 75},
    "splash_jet": {"type": "water", "power": 26},
    "vine_lash": {"type": "grass", "power": 26},
    "spark_bolt": {"type": "spark", "power": 28, "accuracy": 90},
    "rock_toss": {"type": "rock", "power": 30, "accuracy": 85},
    "gust": {"type": "air", "power": 24},
    "shell_guard": {"type": "normal", "script": "shell_guard", "priority": 4},
    "last_stand": {"type": "normal", "script": "last_stand", "estimate": 10},
    "siphon": {"type": "grass", "script": "siphon", "power": 16, "estimate": 20},
    "storm_call": {"type": "spark", "script": "call_weather", "weather": "storm"},
    "rain_call": {"type": "water", "script": "call_weather", "weather": "rain"},
}

# Percent of the damage an attack type does to a monster type; 100 if absent.
TYPE_CHART = {
    "fire": {"grass": 200, "fire": 50, "water": 50, "rock": 50},
    "water": {"fire": 200, "rock": 200, "water": 50, "grass": 50},
    "grass": {"water": 200, "rock": 200, "grass": 50, "fire": 50, "air": 50},
    "spark": {"water": 200, "air": 200, "spark": 50, "grass": 50},
    "rock": {"fire": 200, "air": 200, "rock": 50},
    "air": {"grass": 200, "spark": 50, "rock": 50},
}

# boost   percent of the damage an attack type does in this weather
# wear    every active monster not of an immune type loses 1/wear of its max hp each turn
WEATHERS = {
    "clear": {},
    "rain": {"boost": {"water": 150, "fire": 50}},
    "drought": {"boost": {"fire": 150, "water": 50}},
    "storm": {"boost": {"spark": 150}, "wear": 16, "immune": ["rock"]},
}

# on      "turn" hurts active monsters each turn, "entry" hurts a monster that switches in
# wear    the share of max hp lost, as for weather
HAZARDS = {
    "lava": {"on": "turn", "wear": 10, "immune": ["fire"]},
    "spikes": {"on": "entry", "wear": 8, "immune": ["air"]},
}

GUARD_TIME = 2  # how long shell_guard lasts, in game time
BURN_WEAR = 8
TEAM_SIZE = 3

def effectiveness(attack_type, monster_type):
    return TYPE_CHART.get(attack_type, {}).get(monster_type, 100)

def boost(attack_type, weather):
    return WEATHERS[weather].get("boost", {}).get(attack_type, 100)
