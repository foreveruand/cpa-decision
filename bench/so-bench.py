import json, sys, time, urllib.request, yaml, collections

cfg = yaml.safe_load(open("/root/projects/llm-proxy/CLIProxyAPI/data/config.yaml"))
def _find_or(node):
    if isinstance(node, dict):
        if node.get("name") == "OpenRouter" and ("api-key-entries" in node or "keys" in node):
            return (node.get("api-key-entries") or node.get("keys"))[0]["api-key"]
        node = list(node.values())
    if isinstance(node, list):
        for v in node:
            k = _find_or(v)
            if k: return k
    return None
K = _find_or(cfg)

# (label, prompt) — real tasks and their intended tier from the "crm go" session
T = [
 ("complex", "Выдели из PHP-бэкенда сервис рабочего времени. Нужен план переключения без двоевластия: события, проекции, порядок отключения PHP-таблиц, откат."),
 ("complex", "Владелец отказался от «применённых групп» расписания. Исследуй текущую модель и предложи новую: шаблон — заготовка часов, правила рендерятся в расписание, плюс копирование периода. Учти последствия для уже выпущенного."),
 ("complex", "Карточка сотрудника теряет введённые специализации, если сохранить раздел во время другого сохранения. Найди все гонки reconcile и черновиков и спроектируй модель жизненного цикла."),
 ("complex", "Миграция цвета специализаций с 5 слов Joy на набор из 11 ключей. Существующие записи переводятся без потерь, старый фронт работает до выката."),
 ("standard", "Задача 6.1: подключи новую рамку оболочки ко всем маршрутам CRM, вставь поиск, колокольчик и профиль в слоты, проверь 15 страниц на стенде."),
 ("standard", "В crm-staff запрети запись цвета вне набора: ошибка валидации с ключом, тест red→green."),
 ("standard", "Шаблон расписания не сохраняется: yup ждёт week, а enum отдаёт WEEK. Тест, фикс, релиз, пин на оба стенда."),
 ("standard", "Пока раздел сохраняется, dropzone фото принимает файл и теряет его. Сделай drop неактивным и добавь тест."),
 ("standard", "Разведи два OpenSpec change: замени timingGroupCreate на renderSchedule в одном сценарии и проверь validate --strict."),
 ("review", "Независимое ревью фикса карточки: закрыты ли две найденные потери данных, нет ли новых. Попробуй сломать сам, BLOCK только за потерю данных или права."),
 ("review", "Ревью MR переноса резолвера PHP→Go на паритет и архитектуру."),
 ("simple", "Смёржи origin/master в интеграционную ветку; при конфликте — стоп и список файлов. Прогони тесты и замеры, запиши строку в журнал."),
 ("simple", "Какая версия crm и crm-staff закреплена на crm-dev и crm-demo, совпадает ли /env.js?"),
 ("simple", "Закрепи crm@2.86.2 по digest на обоих стендах в cicd/apps, MR, merge, проверь Argo Synced/Healthy."),
 ("simple", "Перескажи раздел «Дефекты» из отчёта и посчитай, сколько шагов сценария прошли."),
]
Q = {"tier": {"type": "choice", "instructions": "Which model tier should handle the software task in `prompt`?",
              "criteria": {"simple": "Lookup, version check, mechanical step with clear stop conditions, summarizing",
                           "standard": "Ordinary feature, fix by known diagnosis, routine code with a test",
                           "complex": "Architecture, migration with data-loss risk, hard concurrency diagnosis, redesign",
                           "review": "Independent review or audit of someone else's change"}},
     "git": {"type": "bool", "instructions": "Does the task require git operations such as commit, merge, MR or push?"}}
GIT = {5, 7, 12, 14}  # 1-based indices with explicit git/MR/merge/release work

models = sys.argv[1:] or ["perplexity/pplx-decider-v1.3:free", "perplexity/pplx-decider-flash-v1.3:free", "antdigital/lingdt-decision-fast-1.0:free"]
for m in models:
    ok = 0; gitok = 0; lat = []; toks = 0; conf = collections.Counter(); misses = []
    for i, (label, prompt) in enumerate(T, 1):
        q = json.loads(json.dumps(Q)); q["git"]["type"] = "noul"
        body = json.dumps({"model": m, "state": {"prompt": prompt}, "questions": q}).encode()
        req = urllib.request.Request("https://openrouter.ai/api/v1/systemone", data=body,
                                     headers={"Authorization": "Bearer " + K, "Content-Type": "application/json"})
        t0 = time.time()
        try:
            r = json.loads(urllib.request.urlopen(req, timeout=40).read())
        except Exception as e:
            misses.append(f"#{i} ERR {e}"); continue
        lat.append(time.time() - t0)
        toks += (r.get("usage") or {}).get("input_tokens", 0)
        got = r["answers"]["tier"].get("choice")
        pg = r["answers"].get("git", {}).get("noul")
        conf[(label, got)] += 1
        if got == label: ok += 1
        else: misses.append(f"#{i} {label}->{got}")
        if pg is not None and (pg >= 0.5) == (i in GIT): gitok += 1
    lat.sort()
    p50 = lat[len(lat)//2] if lat else 0
    print(f"\n{m}\n  tier accuracy {ok}/{len(T)}   git flag {gitok}/{len(T)}   p50 {p50:.2f}s  max {max(lat or [0]):.2f}s   input tokens {toks}")
    print("  misses:", "; ".join(misses) or "none")
