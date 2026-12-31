# Questions about the board, shared by rules and lenses.

ARENA = "arena"

def trainer_id(actor_id):
    return "trainer_" + actor_id

def players(world):
    return [a.actor_id for a in world.actors() if a.role == "player"]

def foe_of(world, actor_id):
    return [p for p in players(world) if p != actor_id][0]

def active(world, actor_id):
    return world.get_entity(world.out_edges(trainer_id(actor_id), "active")[0].to_id)

def team(world, actor_id):
    return [world.get_entity(r.to_id) for r in world.out_edges(trainer_id(actor_id), "owns")]
