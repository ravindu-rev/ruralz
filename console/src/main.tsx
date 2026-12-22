// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { createRoot } from "react-dom/client";
import { App } from "./app/App";
import { ServicesProvider, createServices } from "./app/context";
import { screens } from "./screens";
import "./styles/tokens.css";
import "./styles/console.css";

const root = document.getElementById("root");
if (root !== null) {
  createRoot(root).render(
    <ServicesProvider services={createServices()}>
      <App screens={screens} />
    </ServicesProvider>,
  );
}
