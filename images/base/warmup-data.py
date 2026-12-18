"""The build warmup of the data variant of the image (BOXD_WARMUP_COMMAND).

A box starts from a snapshot of the runtime, and a file of the snapshot is
slow the first time it is read: the first `import pandas` of a box took half
a minute. AgentCore makes fast, for new boxes, what is read while the warmup
hook runs. So this reads what code in a box reads first: it imports the
packages of requirements-data.txt and uses the common ones once. It writes
only into a directory of its own under /tmp, which it removes.

With --check a failure is an error: the build of the image runs it so.
"""

import importlib
import os
import sys
import tempfile

MODULES = """
numpy pandas scipy scipy.stats scipy.optimize scipy.linalg scipy.sparse scipy.signal
scipy.interpolate scipy.integrate sklearn sklearn.linear_model sklearn.ensemble
sklearn.cluster sklearn.preprocessing sklearn.model_selection sklearn.metrics
sklearn.decomposition sympy networkx matplotlib matplotlib.pyplot seaborn PIL.Image
PIL.ImageDraw PIL.ImageFont openpyxl xlrd xlsxwriter docx pptx pypdf pdfplumber requests
httpx bs4 lxml.etree lxml.html yaml jinja2 tabulate tqdm
json csv sqlite3 zipfile datetime decimal statistics
""".split()

failed = []

for name in MODULES:
    try:
        importlib.import_module(name)
    except Exception as err:  # a missing package must not stop the rest
        failed.append(f"{name}: {err}")

with tempfile.TemporaryDirectory(prefix="boxd-warmup-") as tmp:
    try:
        import matplotlib.pyplot as plt
        import numpy as np
        import pandas as pd
        from PIL import Image
        from sklearn.linear_model import LinearRegression

        df = pd.DataFrame({"n": np.arange(50), "v": np.random.default_rng(0).normal(size=50)})
        df["g"] = df["n"] % 3
        df.groupby("g")["v"].describe()
        df.to_csv(os.path.join(tmp, "t.csv"), index=False)
        pd.read_csv(os.path.join(tmp, "t.csv"))
        df.to_excel(os.path.join(tmp, "t.xlsx"), index=False)
        pd.read_excel(os.path.join(tmp, "t.xlsx"))
        LinearRegression().fit(df[["n"]], df["v"])

        fig, ax = plt.subplots()
        df.plot(x="n", y="v", ax=ax)
        ax.set_title("warmup")
        fig.savefig(os.path.join(tmp, "c.png"))
        fig.savefig(os.path.join(tmp, "c.svg"))
        plt.close(fig)
        Image.open(os.path.join(tmp, "c.png")).convert("RGB").resize((64, 48)).save(os.path.join(tmp, "c.jpg"), "JPEG")
    except Exception as err:
        failed.append(f"use: {err}")

print(f"warmup: {len(MODULES) - len(failed)} of {len(MODULES)} modules", *failed, sep="\n")

if failed and "--check" in sys.argv:
    sys.exit(1)
