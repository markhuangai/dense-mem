import type { FullResult, Reporter, TestCase, TestResult, TestStep } from "@playwright/test/reporter";

const stage = /^[a-z0-9_]{1,64}$/;
export default class OnboardingReporter implements Reporter {
  printsToStdio() { return true; }
  onStepEnd(_: TestCase, _result: TestResult, step: TestStep) {
    if (step.category === "test.step" && stage.test(step.title)) {
      console.log(JSON.stringify({ event: "onboarding_browser_step", stage: step.title, state: step.error ? "failed" : "passed" }));
    }
  }
  onTestEnd(test: TestCase, result: TestResult) {
    console.log(JSON.stringify({ event: "onboarding_browser_result", project: test.parent.project()?.name, state: result.status }));
  }
  onEnd(result: FullResult) {
    console.log(JSON.stringify({ event: "onboarding_browser_completed", state: result.status }));
  }
}
