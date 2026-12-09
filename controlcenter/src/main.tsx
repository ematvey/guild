import React from "react";
import ReactDOM from "react-dom/client";
import ControlApp from "./ControlApp";
import "./styles.css";

document.documentElement.dataset.surface = "control";

ReactDOM.createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <ControlApp />
  </React.StrictMode>,
);
