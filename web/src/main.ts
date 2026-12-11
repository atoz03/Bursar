import { createApp } from "vue";
import ElementPlus from "element-plus";
import "element-plus/dist/index.css";
import "./styles/global.css";
import "./styles/mobile.css";
import App from "./App.vue";
import { router } from "./router";
import { setupMathSupport } from "./lib/math";
import { setupDeviceDetection } from "./lib/device";

setupDeviceDetection();
setupMathSupport();
createApp(App).use(router).use(ElementPlus).mount("#app");
