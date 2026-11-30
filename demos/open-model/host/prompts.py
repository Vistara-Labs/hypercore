#!/usr/bin/env python3
"""Writes prompts.json: 100 seeded, unique world specs (10 settings x 10 moods, each with a palette, creature, time of day).
    python3 -I prompts.py [--n 100] [--seed 30] > prompts.json"""
import argparse, json, random

SETTINGS = ["lava forge", "coral reef", "neon city", "desert ruins", "ice cave", "floating market", "mushroom forest",
            "cloud temple", "robot junkyard", "cherry-blossom shrine"]
MOODS = ["cozy", "mysterious", "festive", "stormy", "dreamy", "ancient", "playful", "eerie", "serene", "bustling"]
PALETTES = {"ember": "#ff6b35 #f7c59f #2e294e", "lagoon": "#00a6a6 #bbdef0 #f08700", "neon": "#ff00a0 #00f0ff #1b1b3a",
            "sage": "#84a98c #cad2c5 #354f52", "dusk": "#f4a261 #e76f51 #264653"}
CREATURES = ["fox", "whale", "owl", "dragonfly", "tortoise"]
TIMES = ["dawn", "noon", "golden hour", "dusk", "night"]
SHAPES = ["floating island", "tiny planet"]


def make(n, seed):
    rng = random.Random(seed)
    pairs = [(s, m) for s in SETTINGS for m in MOODS]
    rng.shuffle(pairs)
    out = []
    for i, (setting, mood) in enumerate(pairs[:n]):
        pal = rng.choice(list(PALETTES)); cre = rng.choice(CREATURES); tod = rng.choice(TIMES); shape = SHAPES[i % 2]
        label = f"{mood} {setting} · {cre} · {tod}"
        prompt = (f"A {mood} {setting} on a {shape}, at {tod}. Palette {pal} ({PALETTES[pal]}). "
                  f"A small {cre} made of primitives moves around it. Add 3-6 setting-specific props and fitting light for {tod}.")
        out.append({"agent": f"w-{i + 1:03d}", "setting": setting, "mood": mood, "palette": pal, "colors": PALETTES[pal].split(),
                    "creature": cre, "time": tod, "shape": shape, "label": label, "prompt": prompt})
    return out


if __name__ == "__main__":
    ap = argparse.ArgumentParser(); ap.add_argument("--n", type=int, default=100); ap.add_argument("--seed", type=int, default=30)
    a = ap.parse_args()
    print(json.dumps(make(a.n, a.seed), indent=1, ensure_ascii=False))
