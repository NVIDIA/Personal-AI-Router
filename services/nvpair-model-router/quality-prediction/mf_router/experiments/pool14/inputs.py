"""The text sent to a candidate model for each query."""

import ast

GSM8K_QUESTION = "Question: "
GSM8K_TAIL = "\nAnswer:"


def send_text(dataset, prompt, model_input):
    """``model_input`` as is.  GSM8K is the exception: its stored
    ``model_input`` is only the few-shot block, so the question is appended
    exactly as the historical collector built the request."""
    if dataset != "gsm8k":
        return model_input
    parts = ast.literal_eval(prompt)
    return f"{parts[0]}{GSM8K_QUESTION}{parts[-1]}{GSM8K_TAIL}"


def input_defects(queries, dataset):
    """Ids of queries whose stored ``model_input`` is not the single text of
    the historical prompt."""
    defects = []
    for row in queries.itertuples(index=False):
        parts = ast.literal_eval(row.prompt)
        if dataset == "gsm8k":
            intact = len(parts) == 2 and parts[0] == row.model_input
        else:
            intact = [row.model_input] == [str(part) for part in parts]
        if not intact:
            defects.append(str(row.sample_id))
    return defects
