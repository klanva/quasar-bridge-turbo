#!/usr/bin/env python3
"""
Non-destructive config patcher for QuasarBridge 0.8.2-turbo.3 on Yandex Station Mini 2.

Preserves all credentials, auth file paths, tokens, listen/upstream addresses,
diagnostics settings, and AirPlay configuration verbatim. Only updates:
  - routing.rules (cleans false positives, removes dead rules, adds fast Yandex shortcuts)
  - routing.refusal (expands standalone Alice refusal detection)
  - dialogue_context (tighter TTL/turns/chars for faster, cleaner voice replies)
  - llm_model / llm_reasoning_effort / llm_tts_markup / llm_system_prompt (pure fast gpt-6-luna)

Usage:
  python patch_speaker_config.py --input config.json --output config.patched.json
  python patch_speaker_config.py --in-place config.json
"""

import argparse
import json
import sys
from pathlib import Path

STRIP_PREFIXES = [
    "спроси у нейросети",
    "спроси нейросеть",
    "спроси у своей модели",
    "спроси свою модель",
    "спроси модель",
]

OPTIMIZED_SYSTEM_PROMPT = (
    "Ты молниеносный и живой голосовой собеседник на Яндекс Станции. "
    "Отвечай сразу по делу, естественным разговорным русским языком — без вводных фраз, канцелярита, списков и разметки. "
    "Первое предложение делай коротким (до 10–12 слов) и сразу с главным ответом; по умолчанию укладывайся в 1–2 предложения (подробнее только если явно попросят). "
    "Пиши числа, даты и единицы так, чтобы их приятно слушалось вслух. "
    "Английские термины и аббревиатуры, которые синтезатор может исказить, пиши по-русски как произносятся (например: Вай-Фай, Эй-Пи-Ай, Гитхаб). "
    "Для базовых знаний, объяснений и логики отвечай сразу без поиска. "
    "Если спрашивают про свежие события, курсы, цены, незнакомые модели, версии, программы или факты, в которых ты не уверен, — сразу используй веб-поиск и дай готовый ответ. "
    "Никогда не пиши «проверю» или «поищу» вместо самого ответа и не переспрашивай уточнения."
)

OPTIMIZED_RULES = [
    {
        "name": "speaker_playback",
        "route": "yandex",
        "match": {
            "regex": (
                r"^\s*(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:"
                r"хватит|стоп|пауза|отбой|тихо|помолчи|молчи|заткнись|"
                r"останови(?:те)?|продолжай(?:те)?|продолжи(?:те)?|"
                r"без\s+звука|выключи(?:те)?\s+звук|убери(?:те)?\s+звук|верни(?:те)?\s+звук|"
                r"(?:останови(?:те)?|выключи(?:те)?|прекрати(?:те)?)\s+(?:музыку|воспроизведение|песню|песни|трек|радио|подкаст)|"
                r"поставь(?:те)?\s+на\s+паузу|"
                r"(?:продолжи(?:те)?|возобнови(?:те)?)\s+(?:музыку|воспроизведение|песню|трек|подкаст)|"
                r"(?:следующий|предыдущий)\s+(?:трек|выпуск)|следующая\s+песня|предыдущая\s+песня|"
                r"дальше|назад|с\s+начала|в\s+начало|перемешай|перемешать|на\s+повтор|отключи\s+повтор|выключи\s+повтор|"
                r"поставь\s+лайк|мне\s+нравится|не\s+нравится|дизлайк|добавь\s+в\s+избранное|убери\s+из\s+избранного"
                r")[,\s]*(?:пожалуйста)?[.!?]*\s*$"
            )
        },
    },
    {
        "name": "tts_whisper",
        "route": "yandex",
        "match": {
            "regex": (
                r"^[\s\p{Z}]*(?:алиса[\s\p{Z},:]+)?(?:пожалуйста[\s\p{Z},:]+)?"
                r"(?:скажи[\s\p{Z}]+(?:ш[её]потом(?:[\s\p{Z}]+привет)?|что[-\s\p{Z}]+нибудь[\s\p{Z}]+ш[её]потом)|говори[\s\p{Z}]+ш[её]потом)"
                r"(?:[\s\p{Z},]+пожалуйста)?[\s\p{Z},.!?]*$"
            )
        },
    },
    {
        "name": "complex_queries",
        "route": "llm",
        "match": {
            "contains_any": STRIP_PREFIXES
            + [
                "поищи",
                "загугли",
                "найди в интернете",
                "напиши код",
                "напиши программу",
                "реши задачу",
                "проанализируй",
                "сравни варианты",
                "объясни подробно",
            ]
        },
    },
    {
        "name": "yandex_actions",
        "route": "yandex",
        "match": {
            "regex": (
                r"^\s*(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:"
                r"включи|вруби|поставь|запусти|сыграй|выключи|отключи|убавь|прибавь|приглуши|"
                r"засеки|разбуди|"
                r"подключи(?:\s+телефон|\s+колонку|\s+блютуз|\s+bluetooth|сь\s+к)?|"
                r"отключи(?:\s+телефон|\s+колонку|\s+блютуз|\s+bluetooth|сь\s+от)?|"
                r"сделай(?:\s+звук|\s+музыку|\s+громкость|\s+яркость)?\s+(?:по)?(?:тише|громче|на\s+\d+|ярче|темнее)|"
                r"добавь\s+в\s+список|удали\s+из\s+списка|"
                r"перемотай|переключи|пропусти|позвони|набери|позови\s+всех|"
                r"подбрось\s+монет|брось\s+кубик|ор[её]л\s+или\s+решка|случайное\s+число|"
                r"давай\s+поиграем|поиграем\s+в|сыграем\s+в|"
                r"расскажи\s+(?:анекдот|шутку|сказку)|"
                r"переведи\s+\S+(?:\s+\S+){0,3}\s+на\s+(?:английск|русск|немецк|французск|испанск)|"
                r"доброе\s+утро|спокойной\s+ночи"
                r")(?:\s|$|[,.!?])"
            ),
            "contains_none": STRIP_PREFIXES
            + [
                "как включить",
                "как выключить",
                "почему не включается",
                "сайт",
                "http",
            ],
        },
    },
    {
        "name": "yandex_now_playing",
        "route": "yandex",
        "match": {
            "regex": (
                r"(?:что|какая|какой|кто)(?:\s+(?:это|сейчас|тут|здесь|же|только\s+что|у\s+нас))*\s+"
                r"(?:за\s+)?(?:песн[яюи]|трек|музык[ау]|мелоди[яю]|композици[яю]|исполнител[ья]|групп[ау]|играет|играла|звучит|звучала|по[её]т|пел[аи]?)(?:$|\s|[,.!?])"
                r"|как\s+называется(?:\s+(?:эта|этот|та|сейчас))*\s+(?:песн[яю]|трек|музык[ау]|мелоди[яю]|композици[яю]|групп[ау])"
                r"|(?:узнай|распознай)(?:\s+что)?(?:\s+за)?\s+(?:песн[яю]|трек|музык[ау]|мелоди[яю]|играет)"
            ),
            "contains_none": STRIP_PREFIXES,
        },
    },
    {
        "name": "yandex_weather_and_utils",
        "route": "yandex",
        "match": {
            "regex": (
                r"(?:будет\s+ли|ид[её]т\s+ли|пойд[её]т\s+ли)\s+(?:дожд|снег|град)"
                r"|сколько\s+градусов(?:\s+(?:на\s+улице|сегодня|завтра|сейчас|в\s+\p{L}+))?"
                r"|(?:холодно|тепло|жарко)\s+(?:ли\s+)?на\s+улице"
                r"|прогноз\s+(?:погоды|на\s+(?:сегодня|завтра|неделю))"
                r"|сколько\s+осталось(?:\s+(?:до\s+таймера|на\s+таймере|времени\s+на\s+таймере))?(?:$|[,.!?])"
                r"|сколько\s+(?:сантиметров|миллиметров|метров|километров|граммов|килограммов|литров|миль|футов|дюймов|фунтов)\s+в\s+"
                r"|курс\s+(?:доллара|евро|юаня|рубля)"
                r"|утреннее\s+шоу"
            ),
            "contains_none": STRIP_PREFIXES,
        },
    },
    {
        "name": "yandex_services",
        "route": "yandex",
        "match": {
            "contains_any": [
                "погода",
                "погоду",
                "пробки",
                "сколько ехать",
                "список покупок",
                "список дел",
                "таймер",
                "будильник",
                "напоминани",
                "напомни",
                "музыку",
                "музыка",
                "мою волну",
                "моя волна",
                "плейлист",
                "радио",
                "песню",
                "песни",
                "трек",
                "погромче",
                "потише",
                "громкость",
                "белый шум",
                "звуки дождя",
                "звуки природы",
                "найди телефон",
                "блютуз",
                "bluetooth",
                "сопряжение",
                "радионян",
                "яркость часов",
                "выключи часы",
                "включи часы",
                "ночной режим",
                "детский режим",
                "режим не беспокоить",
            ],
            "contains_none": STRIP_PREFIXES,
        },
    },
]

OPTIMIZED_REFUSAL = {
    "enabled": True,
    "prefixes": [
        "не могу",
        "я не могу",
        "я не буду",
        "не буду",
        "не поняла",
        "я не поняла",
        "не понял",
        "я не понял",
        "извините",
        "простите",
        "к сожалению",
        "не знаю",
        "я не знаю",
        "я пока не умею",
        "пока не умею",
        "увы",
        "ой",
        "хм",
        "давайте",
        "я бы",
        "ничего",
        "я ещё",
        "я еще",
        "не хочу",
        "не в курсе",
        "я не в курсе",
    ],
    "contains_any": [
        "не могу помочь",
        "не могу обсуждать",
        "не могу выполнить",
        "не могу понять",
        "не могу ответить",
        "не могу найти",
        "не буду отвечать",
        "не поняла",
        "не понял",
        "не понимаю",
        "не удалось понять",
        "не знаю",
        "не умею",
        "не отвечу",
        "ничего не нашл",
        "не получилось",
        "сменим тему",
        "запуталась",
        "только учусь",
        "не хочу об этом",
        "не в курсе",
    ],
}


def patch_config(cfg: dict, city: str = "", model: str = "") -> dict:
    # Preserve the user's chosen llm_model unless --model is explicitly passed.
    if model.strip():
        cfg["llm_model"] = model.strip()
    cfg["llm_reasoning_effort"] = "none"
    cfg["llm_tts_markup"] = False
    cfg["llm_strip_prefixes"] = STRIP_PREFIXES
    prompt = OPTIMIZED_SYSTEM_PROMPT
    city = city.strip()
    if city:
        prompt = f"{prompt} Город по умолчанию — {city}."
    cfg["llm_system_prompt"] = prompt

    cfg["dialogue_context"] = {
        "enabled": True,
        "ttl_seconds": 120,
        "max_turns": 3,
        "max_chars": 2000,
    }
    cfg["local_progress"] = {
        "enabled": True,
        "after_ms": 4500,
        "interval_ms": 5000,
    }

    routing = cfg.setdefault("routing", {})
    routing["rules"] = OPTIMIZED_RULES
    routing["default_route"] = "llm"
    routing["refusal"] = OPTIMIZED_REFUSAL
    if isinstance(routing.get("classifier"), dict):
        routing["classifier"]["enabled"] = False

    return cfg


def main() -> int:
    parser = argparse.ArgumentParser(description="Patch QuasarBridge config.json cleanly.")
    parser.add_argument("--input", "-i", help="Input config.json path")
    parser.add_argument("--output", "-o", help="Output patched config.json path")
    parser.add_argument("--in-place", help="Patch config.json in place (writes backup .bak first)")
    parser.add_argument("--city", default="", help="Optional default city to append to the system prompt")
    parser.add_argument("--model", default="", help="Optional llm_model override (keeps current model by default)")
    args = parser.parse_args()

    if args.in_place:
        src = Path(args.in_place)
        dst = src
        backup = src.with_suffix(src.suffix + ".bak")
        backup.write_bytes(src.read_bytes())
    elif args.input and args.output:
        src = Path(args.input)
        dst = Path(args.output)
    else:
        parser.error("Specify either --in-place PATH or both --input and --output")

    data = json.loads(src.read_text(encoding="utf-8-sig"))
    patched = patch_config(data, city=args.city, model=args.model)
    with dst.open("w", encoding="utf-8", newline="\n") as f:
        f.write(json.dumps(patched, ensure_ascii=False, indent=2) + "\n")
    print(f"Patched config written to {dst} (rules={len(patched['routing']['rules'])}, ttl={patched['dialogue_context']['ttl_seconds']}s)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
